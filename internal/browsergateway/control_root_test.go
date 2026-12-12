package browsergateway

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// controlHelperEnv names the socket a helper process serves a control channel on, as whatever
// account it was started as: a listening end that is neither root nor the gateway.
const controlHelperEnv = "BILLET_TEST_GATEWAY_CONTROL_HELPER"

func TestMain(m *testing.M) {
	if path := os.Getenv(controlHelperEnv); path != "" {
		os.Exit(serveControlHelper(path))
	}

	os.Exit(m.Run())
}

// serveControlHelper serves a control channel at path, admitting every peer, until killed.
func serveControlHelper(path string) int {
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", path)
	if err != nil {
		fmt.Println("listen:", err)

		return 2
	}

	fmt.Println("ready")

	s := &ControlServer{Registry: NewRegistry(), Admit: func(int) bool { return true }, Log: slog.New(slog.DiscardHandler)}
	_ = s.Serve(context.Background(), l.(*net.UnixListener)) //nolint:errcheck // it serves until killed

	return 0
}

// A NODE HOLDS THE SOCKET AND ITS PEER APART: as root, two accounts that are neither root nor the
// gateway (nobody and nogroup's 65533). A socket handed to nobody while root listens is refused by
// the socket, its peer being trusted; a socket handed to the gateway while nobody listens is
// refused by its peer, the socket being trusted. Each proof refuses alone.
func TestANodeHoldsTheSocketAndItsPeerApart(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which alone may hand a socket to another account or start one as it")
	}

	const nobody, gateway = 65534, 65533

	// NO GATEWAY ACCOUNT NAMED IS NONE, though root holds and serves the socket: zero is no account.
	r := newControlRig(t, func(uid int) bool { return uid == 0 })
	if _, err := (&Control{Path: r.path}).Identity(t.Context()); !errors.Is(err, ErrNotTheGateway) ||
		!strings.Contains(err.Error(), "no gateway account") {
		t.Errorf("no gateway account named, root serving: %v, want refused", err)
	}

	// THE SOCKET NOBODY'S, ITS LISTENER ROOT: refused by the socket.
	if err := os.Chown(r.path, nobody, nobody); err != nil {
		t.Fatal(err)
	}

	if _, err := (&Control{Path: r.path, GatewayUID: gateway}).Identity(t.Context()); !errors.Is(err, ErrNotTheGateway) ||
		!strings.Contains(err.Error(), "the socket") {
		t.Errorf("a socket nobody holds, root listening: %v, want refused by the socket", err)
	}

	// THE SOCKET THE GATEWAY'S, ITS LISTENER NOBODY: refused by its peer.
	dir, err := os.MkdirTemp("", "gwr") //nolint:usetesting // a Unix socket's path bound
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	if dir, err = filepath.EvalSymlinks(dir); err != nil || os.Chmod(dir, 0o777) != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "control.sock")

	helper := exec.Command(os.Args[0], "-test.run=^$") //nolint:noctx // killed by the test's cleanup
	helper.Env = append(os.Environ(), controlHelperEnv+"="+path)
	helper.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: nobody, Gid: nobody}}

	out, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = helper.Process.Kill() //nolint:errcheck // it may have ended
		_ = helper.Wait()         //nolint:errcheck // a killed helper's status says nothing
	})

	ready := make(chan string, 1)

	go func() {
		line, _ := bufio.NewReader(out).ReadString('\n') //nolint:errcheck // an empty line is no ready
		ready <- line
	}()

	select {
	case line := <-ready:
		if line != "ready\n" {
			t.Fatalf("the helper said %q", line)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the helper never served")
	}

	if os.Chmod(dir, 0o755) != nil || os.Chown(path, gateway, gateway) != nil {
		t.Fatal("hand the socket to the gateway")
	}

	if _, err := (&Control{Path: path, GatewayUID: gateway}).Identity(t.Context()); !errors.Is(err, ErrNotTheGateway) ||
		!strings.Contains(err.Error(), "its peer") {
		t.Errorf("the gateway's socket, nobody listening: %v, want refused by its peer", err)
	}
}
