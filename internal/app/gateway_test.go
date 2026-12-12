package app

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
)

// gatewayDir is a directory for a gateway's state and socket, directly under /tmp (a root-owned
// sticky directory, its links resolved), so a node's proof of the socket's directories holds and
// the socket's path stays within its bound.
func gatewayDir(t *testing.T) string {
	t.Helper()

	dir, err := os.MkdirTemp("/tmp", "gwa") //nolint:usetesting // a node's proof walks above it, and a socket's path is bounded
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) }) //nolint:errcheck // a cleanup that fails leaves a temporary directory

	if dir, err = filepath.EvalSymlinks(dir); err != nil || os.Chmod(dir, 0o755) != nil {
		t.Fatal(err)
	}

	return dir
}

// freePort is a TCP port on the loopback nothing listens on now.
func freePort(t *testing.T) int {
	t.Helper()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	port := l.Addr().(*net.TCPAddr).Port //nolint:errcheck // a TCP listener's address
	_ = l.Close()

	return port
}

// A GATEWAY SERVES SESSIONS UNDER THE KEY ITS NODES PIN: started on a config of its own, the
// identity a node learns over its control socket is the SHA-256 of the public key its sessions'
// listener serves, a node registers a session there, and the same key serves again after a restart,
// made once and never replaced.
func TestAGatewayServesSessionsUnderTheKeyItsNodesPin(t *testing.T) {
	t.Parallel()

	dir := gatewayDir(t)
	cfg := &config.GatewayConfig{
		Listen: "127.0.0.1:" + strconv.Itoa(freePort(t)), StateDir: filepath.Join(dir, "state"),
		ControlSocket: filepath.Join(dir, "control.sock"), NodeUID: os.Getuid(), Resolvers: []string{"127.0.0.1:53"},
	}

	serve := func() (context.CancelFunc, chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)

		go func() { done <- ServeGateway(ctx, cfg, slog.New(slog.DiscardHandler)) }()

		return cancel, done
	}

	cancel, done := serve()

	control := browsergateway.NewControl(cfg.ControlSocket, os.Getuid())

	identity := func() [32]byte {
		t.Helper()

		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			id, err := control.Identity(t.Context())
			if err == nil {
				return id
			}

			if time.Now().After(deadline) {
				t.Fatalf("the gateway's identity: %v", err)
			}
		}
	}

	served := func() [32]byte {
		t.Helper()

		c, err := (&tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13}}).DialContext(t.Context(), "tcp", cfg.Listen) //nolint:gosec // reading the key it serves
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		leaf := c.(*tls.Conn).ConnectionState().PeerCertificates[0] //nolint:errcheck // a TLS dialer's connection

		return sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	}

	first := identity()
	if got := served(); got != first {
		t.Errorf("the key the sessions' listener serves (%x) is not the identity a node learns (%x)", got, first)
	}

	if err := control.Register(t.Context(), sha256.Sum256([]byte("a session")), []string{"listed.example"}); err != nil {
		t.Errorf("a node's registration: %v", err)
	}

	cancel()

	if err := <-done; err != nil {
		t.Fatalf("the gateway's end: %v", err)
	}

	// A RESTART KEEPS ITS KEY, and its stale socket is its own to remove.
	cancel, done = serve()
	defer func() { cancel(); <-done }()

	if again := identity(); again != first {
		t.Errorf("after a restart the identity is %x, was %x", again, first)
	}

	info, err := os.Stat(filepath.Join(cfg.StateDir, gatewayKeyName))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the key's file: %v, %v", info, err)
	}
}

// A GATEWAY REFUSES A KEY ANOTHER ACCOUNT MAY READ, AND A SOCKET PATH HOLDING WHAT IS NOT ITS OWN
// SOCKET: neither is used.
func TestAGatewayRefusesAKeyOthersMayReadAndAPathNotItsSocket(t *testing.T) {
	t.Parallel()

	dir := gatewayDir(t)

	if _, _, err := gatewayKey(filepath.Join(dir, "state")); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(filepath.Join(dir, "state", gatewayKeyName), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, _, err := gatewayKey(filepath.Join(dir, "state")); err == nil || !strings.Contains(err.Error(), "another account") {
		t.Errorf("a key another account may read: %v, want refused", err)
	}

	file := filepath.Join(dir, "control.sock")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := gatewayControlListener(t.Context(), file); err == nil || !strings.Contains(err.Error(), "not its own socket") {
		t.Errorf("a socket path holding a file: %v, want refused", err)
	}

	if _, err := os.Stat(file); err != nil {
		t.Errorf("the file at the socket's path was removed: %v", err)
	}
}

// gatewayActivationEnv names where a helper started as systemd starts a socket-activated gateway
// writes the address of the control listener it inherited.
const gatewayActivationEnv = "BILLET_TEST_GATEWAY_ACTIVATION"

// TestGatewayActivationHelper is the helper's body, run only by the test below as its child.
func TestGatewayActivationHelper(t *testing.T) {
	out := os.Getenv(gatewayActivationEnv)
	if out == "" {
		t.Skip("run by TestAGatewayTakesTheSocketSystemdHandsIt alone")
	}

	l, err := gatewayControlListener(context.Background(), "/nonexistent/never-bound.sock")
	if err != nil {
		t.Fatal(err)
	}

	if os.Getenv("LISTEN_FDS") != "" || os.Getenv("LISTEN_PID") != "" {
		t.Error("the activation's environment was left for children to inherit")
	}

	if err := os.WriteFile(out, []byte(l.Addr().String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A GATEWAY TAKES THE SOCKET SYSTEMD HANDS IT: started as systemd starts a socket-activated unit
// (its listener at descriptor 3, LISTEN_PID its own pid, LISTEN_FDS one), it serves that listener
// and binds nothing at its configured path, and leaves no activation word for its children.
func TestAGatewayTakesTheSocketSystemdHandsIt(t *testing.T) {
	t.Parallel()

	dir := gatewayDir(t)
	path := filepath.Join(dir, "activated.sock")

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	f, err := l.(*net.UnixListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	out := filepath.Join(dir, "out")

	// LISTEN_PID IS THE CHILD'S OWN: the shell's, which exec keeps.
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `LISTEN_PID=$$ LISTEN_FDS=1 exec "$0" -test.run '^TestGatewayActivationHelper$' -test.count=1`, os.Args[0])
	cmd.Env = append(os.Environ(), gatewayActivationEnv+"="+out)
	cmd.ExtraFiles = []*os.File{f}

	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the activated helper: %v\n%s", err, b)
	}

	got, err := os.ReadFile(out)
	if err != nil || string(got) != path {
		t.Errorf("the helper took %q (%v), want the socket handed it, %s", got, err, path)
	}

	if _, err := os.Stat("/nonexistent/never-bound.sock"); err == nil {
		t.Error("the configured path was bound")
	}

}
