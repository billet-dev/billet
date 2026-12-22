package app

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egressprobe"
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

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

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

	if os.Geteuid() == 0 {
		t.Skip("run unprivileged: the test is the gateway's account and its node's at once, which root's is not")
	}

	dir := gatewayDir(t)
	node := os.Getuid()
	cfg := &config.GatewayConfig{
		Listen: "127.0.0.1:" + strconv.Itoa(freePort(t)), StateDir: filepath.Join(dir, "state"),
		ControlSocket: filepath.Join(dir, "control.sock"), NodeUID: &node, Resolvers: []string{"1.1.1.1:53"},
		EdgeOrigin: "https://127.0.0.1:1",
	}

	var (
		ready   chan struct{}
		unbound error
	)

	// READY MEANS BOTH LISTENERS ARE BOUND, asked at the moment it is said: each is dialled
	// before the call returns, so a readiness said before either is bound fails here, never
	// by a race with what the test dials after.
	bound := func() error {
		c, err := (&net.Dialer{}).DialContext(t.Context(), "unix", cfg.ControlSocket)
		if err != nil {
			return fmt.Errorf("the control socket, at READY: %w", err)
		}

		_ = c.Close()

		s, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", cfg.Listen)
		if err != nil {
			return fmt.Errorf("the sessions' listener, at READY: %w", err)
		}

		_ = s.Close()

		return nil
	}

	serve := func() (context.CancelFunc, chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		ready = make(chan struct{})
		told := ready

		go func() {
			done <- serveGateway(ctx, cfg, slog.New(slog.DiscardHandler), GatewayRun{Ready: func() error {
				unbound = bound()
				close(told)

				return nil
			}})
		}()

		return cancel, done
	}

	cancel, done := serve()

	control := browsergateway.NewControl(cfg.ControlSocket, os.Getuid())

	// ASKED ONCE IT SAYS IT IS READY, AND ONCE ONLY: ready means both listeners are bound.
	identity := func() [32]byte {
		t.Helper()

		select {
		case <-ready:
		case serr := <-done:
			t.Fatalf("the gateway ended before it was ready: %v", serr)
		case <-time.After(10 * time.Second):
			t.Fatal("the gateway never said it was ready")
		}

		if unbound != nil {
			t.Fatalf("the gateway said it was ready before it was: %v", unbound)
		}

		id, err := control.Identity(t.Context())
		if err != nil {
			t.Fatalf("the gateway's identity, asked once it was ready: %v", err)
		}

		return id
	}

	served := func() [32]byte {
		t.Helper()

		c, err := (&tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13}}).DialContext(t.Context(), "tcp", cfg.Listen)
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

	// A SESSION'S EGRESS PROBE IS THE GATEWAY'S TO PRESENT AT THE EDGE ITS FILE NAMES (#1565): taken as
	// a request, not refused as one, and presented nowhere, since that edge is on loopback, which the
	// gateway keeps sessions from: said by that kind (#2113).
	if err := control.Probe(t.Context(), cfg.EdgeOrigin+"/browser/egress-probe", egressprobe.NewSecret("a-probe")); !errors.Is(err,
		egressprobe.ErrKept) {
		t.Errorf("a probe at the gateway's edge answered %v, want it taken and kept from a loopback edge", err)
	}

	if err := control.Probe(t.Context(), "https://127.0.0.1:2/browser/egress-probe", egressprobe.NewSecret("a-probe")); err == nil ||
		!strings.Contains(err.Error(), "names another edge") {
		t.Errorf("a probe at another edge answered %v, want it said to be another edge", err)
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
// writes the address of the control listener it inherited, or why it refused it; and
// gatewayConfiguredEnv the control socket its configuration names.
const (
	gatewayActivationEnv = "BILLET_TEST_GATEWAY_ACTIVATION"
	gatewayConfiguredEnv = "BILLET_TEST_GATEWAY_CONFIGURED"
)

// TestGatewayActivationHelper is the helper's body, run only by the test below as its child.
func TestGatewayActivationHelper(t *testing.T) {
	out := os.Getenv(gatewayActivationEnv)
	if out == "" {
		t.Skip("run by TestAGatewayTakesTheSocketSystemdHandsIt alone")
	}

	took := "refused: "

	l, err := gatewayControlListener(t.Context(), os.Getenv(gatewayConfiguredEnv))
	if err != nil {
		took += err.Error()
	} else {
		took = l.Addr().String()
	}

	if os.Getenv("LISTEN_FDS") != "" || os.Getenv("LISTEN_PID") != "" {
		t.Error("the activation's environment was left for children to inherit")
	}

	if err := os.WriteFile(out, []byte(took), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A GATEWAY TAKES THE SOCKET SYSTEMD HANDS IT: started as systemd starts a socket-activated unit
// (its listener at descriptor 3, LISTEN_PID its own pid, LISTEN_FDS one), it serves that listener,
// never one it binds afresh at its path, and leaves no activation word for its children; one
// handed a socket at another path than it is configured for refuses it.
func TestAGatewayTakesTheSocketSystemdHandsIt(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "linux" {
		t.Skip("socket activation is systemd's, and whether a socket listens is Linux's to say")
	}

	dir := gatewayDir(t)
	path := filepath.Join(dir, "activated.sock")

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	f, err := l.(*net.UnixListener).File() //nolint:errcheck // a unix listen answers a *net.UnixListener
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	activate := func(configured string) string {
		t.Helper()

		out := filepath.Join(t.TempDir(), "out")

		// LISTEN_PID IS THE CHILD'S OWN: the shell's, which exec keeps.
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `LISTEN_PID=$$ LISTEN_FDS=1 exec "$0" -test.run '^TestGatewayActivationHelper$' -test.count=1`, os.Args[0])
		cmd.Env = append(os.Environ(), gatewayActivationEnv+"="+out, gatewayConfiguredEnv+"="+configured)
		cmd.ExtraFiles = []*os.File{f}

		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("the activated helper: %v\n%s", err, b)
		}

		got, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}

		return string(got)
	}

	if got := activate(path); got != path {
		t.Errorf("the helper took %q, want the socket handed it, %s", got, path)
	}

	// THE TEST'S OWN LISTENER STILL SERVES THE PATH: nothing was removed and bound in its place.
	go func() {
		if c, err := (&net.Dialer{}).DialContext(t.Context(), "unix", path); err == nil {
			_ = c.Close()
		}
	}()

	_ = l.(*net.UnixListener).SetDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck // a unix listen answers a *net.UnixListener

	if c, err := l.Accept(); err != nil {
		t.Errorf("the handed socket no longer serves its path: %v", err)
	} else {
		_ = c.Close()
	}

	if got := activate(filepath.Join(dir, "elsewhere.sock")); !strings.Contains(got, "not a Unix stream at") {
		t.Errorf("a socket handed at another path: %q, want refused", got)
	}

	if _, err := os.Lstat(filepath.Join(dir, "elsewhere.sock")); err == nil {
		t.Error("a path it was not handed was bound")
	}
}

// A GATEWAY RUNS AS AN ACCOUNT OF ITS OWN: as the node's account it does not start.
func TestAGatewayRunsAsAnAccountOfItsOwn(t *testing.T) {
	t.Parallel()

	own := os.Geteuid()
	cfg := &config.GatewayConfig{Listen: "127.0.0.1:1", StateDir: "/nonexistent", ControlSocket: "/nonexistent/control.sock",
		NodeUID: &own, Resolvers: []string{"1.1.1.1:53"}}

	if err := ServeGateway(t.Context(), cfg, slog.New(slog.DiscardHandler), GatewayRun{}); err == nil ||
		(!strings.Contains(err.Error(), "never the node's") && !strings.Contains(err.Error(), "never root's")) {
		t.Errorf("a gateway as its node's account: %v, want refused", err)
	}
}

// A GATEWAY'S STATE DIRECTORY IS ITS OWN AND NO ONE ELSE'S TO CHANGE, AND A STALE SOCKET OF ITS
// OWN IS ITS OWN TO REMOVE: a directory another account may write refuses its key; a socket it left
// is removed and bound afresh, opened to its nodes.
func TestAGatewaysStateAndStaleSocketAreItsOwn(t *testing.T) {
	t.Parallel()

	dir := gatewayDir(t)
	state := filepath.Join(dir, "state")

	if err := os.Mkdir(state, 0o777); err != nil || os.Chmod(state, 0o777) != nil {
		t.Fatal(err)
	}

	if _, _, err := gatewayKey(state); err == nil || !strings.Contains(err.Error(), "another account") {
		t.Errorf("a state directory another account may write: %v, want refused", err)
	}

	link := filepath.Join(dir, "linked")
	if err := os.Symlink(state, link); err != nil {
		t.Fatal(err)
	}

	if _, _, err := gatewayKey(link); err == nil || !strings.Contains(err.Error(), "a link is not its own") {
		t.Errorf("a state directory that is a link: %v, want refused as one", err)
	}

	// A DIRECTORY ABOVE THE SOCKET'S IS ROOT'S, as a node's proof requires, never merely the
	// gateway's own (run unprivileged, the test's directories are its own account's).
	if os.Geteuid() != 0 {
		inner := filepath.Join(dir, "own", "run")
		if err := os.MkdirAll(inner, 0o755); err != nil {
			t.Fatal(err)
		}

		if _, err := gatewayControlListener(t.Context(), filepath.Join(inner, "control.sock")); err == nil ||
			!strings.Contains(err.Error(), filepath.Join(dir, "own")+" is not root's") {
			t.Errorf("a directory above the gateway's own: %v, want refused as not root's", err)
		}
	}

	// A CONTROL SOCKET'S DIRECTORY ANOTHER ACCOUNT MAY WRITE refuses the bind, and binds nothing.
	open := filepath.Join(dir, "open")
	if err := os.Mkdir(open, 0o755); err != nil || os.Chmod(open, 0o777) != nil {
		t.Fatal(err)
	}

	if _, err := gatewayControlListener(t.Context(), filepath.Join(open, "control.sock")); err == nil ||
		!strings.Contains(err.Error(), "another account") {
		t.Errorf("a socket directory another account may write: %v, want refused", err)
	}

	if _, err := os.Lstat(filepath.Join(open, "control.sock")); err == nil {
		t.Error("a socket was bound in a directory another account may write")
	}

	path := filepath.Join(dir, "stale.sock")

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}

	ul := l.(*net.UnixListener) //nolint:errcheck // a unix listen answers a *net.UnixListener
	ul.SetUnlinkOnClose(false)
	_ = ul.Close()

	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("the stale socket is not there: %v", err)
	}

	fresh, err := gatewayControlListener(t.Context(), path)
	if err != nil {
		t.Fatalf("a stale socket of its own: %v", err)
	}
	defer fresh.Close()

	if info, err := os.Lstat(path); err != nil || info.Mode().Perm() != 0o666 {
		t.Errorf("the socket bound afresh: %v, %v, want open to its nodes", info, err)
	}
}

// A GATEWAY DENIES ITS OWN ADDRESS, whatever its configuration denies: a public address it listens
// on is never a session's destination.
func TestAGatewayDeniesItsOwnAddress(t *testing.T) {
	t.Parallel()

	deny, err := gatewayDeny(&config.GatewayConfig{Listen: "203.0.113.7:3128", Deny: []string{"198.51.100.0/24"}})
	if err != nil {
		t.Fatal(err)
	}

	for _, a := range []string{"203.0.113.7", "198.51.100.9"} {
		if !slices.ContainsFunc(deny, func(p netip.Prefix) bool { return p.Contains(netip.MustParseAddr(a)) }) {
			t.Errorf("%s is not denied: %v", a, deny)
		}
	}

	if slices.ContainsFunc(deny, func(p netip.Prefix) bool { return p.Contains(netip.MustParseAddr("203.0.113.8")) }) {
		t.Errorf("the gateway's neighbour is denied: %v", deny)
	}
}

// A GATEWAY'S LOOKUP ASKS ITS OWN RESOLVERS THE NAME IT WAS GIVEN, AND NOTHING ELSE: a fully
// qualified name reaches the configured resolver as itself, in turn across them, and never with a
// search domain of the host's appended (on a host with one, as CI's and billet-testenv are).
func TestAGatewaysLookupAsksItsResolversTheNameAlone(t *testing.T) {
	t.Parallel()

	var (
		mu    sync.Mutex
		asked = map[string][]string{}
	)

	stub := func() netip.AddrPort {
		pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = pc.Close() })

		self := pc.LocalAddr().String()

		go func() {
			buf := make([]byte, 1500)

			for {
				n, from, err := pc.ReadFrom(buf)
				if err != nil {
					return
				}

				var m dnsmessage.Message
				if m.Unpack(buf[:n]) != nil || len(m.Questions) != 1 {
					continue
				}

				q := m.Questions[0]

				mu.Lock()
				asked[self] = append(asked[self], q.Name.String())
				mu.Unlock()

				m.Response, m.RecursionAvailable = true, true
				m.RCode = dnsmessage.RCodeNameError

				if q.Name.String() == "public.example." {
					m.RCode = dnsmessage.RCodeSuccess
					if q.Type == dnsmessage.TypeA {
						m.Answers = []dnsmessage.Resource{{
							Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
							Body:   &dnsmessage.AResource{A: [4]byte{203, 0, 113, 9}},
						}}
					}
				}

				if out, err := m.Pack(); err == nil {
					_, _ = pc.WriteTo(out, from) //nolint:errcheck // a reply the lookup waits for or retries
				}
			}
		}()

		return netip.MustParseAddrPort(self)
	}

	one, two := stub(), stub()
	r := gatewayResolver([]netip.AddrPort{one, two})

	addrs, err := r.LookupNetIP(t.Context(), "ip", "public.example.")
	if err != nil || len(addrs) != 1 || addrs[0] != netip.MustParseAddr("203.0.113.9") {
		t.Fatalf("a name the resolvers answer: %v, %v", addrs, err)
	}

	if _, err := r.LookupNetIP(t.Context(), "ip", "nowhere."); err == nil {
		t.Fatal("a name the resolvers refuse was answered")
	}

	mu.Lock()
	defer mu.Unlock()

	for _, server := range []netip.AddrPort{one, two} {
		if len(asked[server.String()]) == 0 {
			t.Errorf("resolver %s was never asked: queries go to the next in turn", server)
		}

		for _, name := range asked[server.String()] {
			if name != "public.example." && name != "nowhere." {
				t.Errorf("resolver %s was asked %q, a name the gateway never named", server, name)
			}
		}
	}
}

// A SOCKET THAT DOES NOT LISTEN IS NOT A LISTENER, whatever Go makes of it: one bound and never
// listening is refused where systemd could hand it, and a listening one is taken.
func TestAGatewayTakesOnlyASocketThatListens(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "linux" {
		t.Skip("socket activation is systemd's, and whether a socket listens is Linux's to say")
	}

	dir := gatewayDir(t)
	path := filepath.Join(dir, "bound.sock")

	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}

	f := os.NewFile(uintptr(fd), "bound")
	defer f.Close()

	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: path}); err != nil {
		t.Fatal(err)
	}

	l, err := net.FileListener(f)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	if listening(l.(*net.UnixListener)) { //nolint:errcheck // a unix socket answers a *net.UnixListener
		t.Error("a socket bound and never listening was taken for a listener")
	}

	live, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(dir, "live.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()

	if !listening(live.(*net.UnixListener)) { //nolint:errcheck // a unix listen answers a *net.UnixListener
		t.Error("a listening socket was not taken for one")
	}
}

// A GATEWAY'S RESOLVERS ARE PUBLIC BY ITS SESSIONS' RULE, whatever its file passed: a NAT64
// address, which could reach a VPC's resolver, refuses its start.
func TestAGatewaysResolversArePublicByItsSessionsRule(t *testing.T) {
	t.Parallel()

	dir := gatewayDir(t)
	node := os.Getuid()
	cfg := &config.GatewayConfig{
		Listen: "127.0.0.1:1", StateDir: filepath.Join(dir, "state"), ControlSocket: filepath.Join(dir, "control.sock"),
		NodeUID: &node, Resolvers: []string{"1.1.1.1:53", "[64:ff9b::a00:2]:53"},
	}

	if err := serveGateway(t.Context(), cfg, slog.New(slog.DiscardHandler), GatewayRun{}); err == nil || !strings.Contains(err.Error(), "not a public address") {
		t.Errorf("a NAT64 resolver: %v, want refused", err)
	}

	if _, err := os.Lstat(cfg.ControlSocket); err == nil {
		t.Error("a gateway refused for its resolvers bound its control socket")
	}
}

// A CONTROL SOCKET'S DIRECTORY ANOTHER ACCOUNT HOLDS refuses the bind; run as root, which can
// hand a directory to nobody.
func TestAGatewaysSocketDirectoryIsRootsOrItsOwn(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, to hand a directory to another account")
	}

	dir := gatewayDir(t)
	theirs := filepath.Join(dir, "theirs")

	if err := os.Mkdir(theirs, 0o755); err != nil || os.Chown(theirs, 65534, 65534) != nil {
		t.Fatal(err)
	}

	if _, err := gatewayControlListener(t.Context(), filepath.Join(theirs, "control.sock")); err == nil ||
		!strings.Contains(err.Error(), "another account's") {
		t.Errorf("a socket directory nobody holds: %v, want refused", err)
	}

	if err := os.Chown(theirs, 0, 0); err != nil {
		t.Fatal(err)
	}

	l, err := gatewayControlListener(t.Context(), filepath.Join(theirs, "control.sock"))
	if err != nil {
		t.Fatalf("a socket directory root holds: %v", err)
	}

	_ = l.Close()

	// A DIRECTORY ABOVE THE SOCKET'S ANOTHER ACCOUNT MAY WRITE, not sticky, refuses the bind: it
	// could rename the socket's directory away. Sticky, it may: /tmp is.
	above := filepath.Join(dir, "above")
	inner := filepath.Join(above, "run")

	if os.Mkdir(above, 0o755) != nil || os.Chmod(above, 0o777) != nil || os.Mkdir(inner, 0o755) != nil {
		t.Fatal("make a directory above another account may write")
	}

	if _, err := gatewayControlListener(t.Context(), filepath.Join(inner, "control.sock")); err == nil ||
		!strings.Contains(err.Error(), above+" may be changed") {
		t.Errorf("a directory above another account may write: %v, want refused by it", err)
	}

	if err := os.Chmod(above, 0o777|fs.ModeSticky); err != nil {
		t.Fatal(err)
	}

	sticky, err := gatewayControlListener(t.Context(), filepath.Join(inner, "control.sock"))
	if err != nil {
		t.Fatalf("a sticky directory above: %v", err)
	}

	_ = sticky.Close()

	// A DIRECTORY ABOVE NOBODY HOLDS is no root's, refused.
	if err := os.Chown(above, 65534, 65534); err != nil {
		t.Fatal(err)
	}

	if _, err := gatewayControlListener(t.Context(), filepath.Join(inner, "control.sock")); err == nil ||
		!strings.Contains(err.Error(), above+" is not root's") {
		t.Errorf("a directory above nobody holds: %v, want refused as not root's", err)
	}
}
