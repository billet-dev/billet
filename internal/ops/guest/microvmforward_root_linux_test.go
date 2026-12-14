package guest

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/microvmegress"
)

// asForwarderAgentEnv, set, makes this test binary a stand-in for a MicroVM's agent starting its
// forwarder: PID 1 of its own pid namespace, the test's accounts mounted over the host's.
const asForwarderAgentEnv = "BILLET_TEST_MICROVM_FORWARDER_AGENT"

// forwarderStandInArgs is what the test hands the stand-in, as JSON in asForwarderAgentEnv.
type forwarderStandInArgs struct {
	Passwd, Group, Bin string
	Extra              []string
}

// runForwarderStandIn mounts its own /proc and the test's accounts, starts the forwarder as root
// (`guest microvm forward`, handed descriptors 3 and 4 as its own), says its pid as its own
// namespace numbers it, and exits as the forwarder does.
func runForwarderStandIn() int {
	var a forwarderStandInArgs
	if err := json.Unmarshal([]byte(os.Getenv(asForwarderAgentEnv)), &a); err != nil {
		fmt.Fprintln(os.Stderr, "forwarder stand-in:", err)

		return 2
	}

	for _, m := range []struct {
		src, at, fstype string
		flags           uintptr
	}{
		{"", "/", "", unix.MS_REC | unix.MS_PRIVATE},
		{"proc", "/proc", "proc", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC},
		{a.Passwd, "/etc/passwd", "", unix.MS_BIND},
		{a.Group, "/etc/group", "", unix.MS_BIND},
	} {
		if err := unix.Mount(m.src, m.at, m.fstype, m.flags, ""); err != nil {
			fmt.Fprintln(os.Stderr, "forwarder stand-in: mount", m.at+":", err)

			return 2
		}
	}

	cmd := exec.Command(a.Bin, append([]string{"guest", "microvm", "forward"}, a.Extra...)...) //nolint:noctx // the stand-in lives as long as the forwarder
	cmd.Env = []string{}
	cmd.ExtraFiles = []*os.File{os.NewFile(3, "listener"), os.NewFile(4, "grant"), os.NewFile(5, "ready")}
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	runtime.LockOSThread()

	if err := cmd.Run(); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return exit.ExitCode()
		}

		fmt.Fprintln(os.Stderr, "forwarder stand-in:", err)

		return 2
	}

	return 0
}

// pinnedGateway is a gateway as a forwarder reaches it: TLS 1.3 on the loopback, reading each
// connection's preamble, saying which credential it named, and echoing what follows.
func pinnedGateway(t *testing.T) (netip.AddrPort, [32]byte, <-chan microvmegress.Credential) {
	t.Helper()

	srv := httptest.NewUnstartedServer(nil)
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	l, err := tls.Listen("tcp", "127.0.0.1:0", srv.TLS)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = l.Close() })

	named := make(chan microvmegress.Credential, 8)

	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}

			go func() {
				defer func() { _ = c.Close() }()

				cred, err := microvmegress.ReadPreamble(c)
				if err != nil {
					return
				}

				named <- cred

				_, _ = io.Copy(c, c) //nolint:errcheck // the echo ends with its client
			}()
		}
	}()

	return netip.MustParseAddrPort(l.Addr().String()), sha256.Sum256(srv.Certificate().RawSubjectPublicKeyInfo), named
}

// startForwarder starts the forwarder through its stand-in, handed a listener at a path of the
// test's, grant on its pipe and a pipe to say it serves on; it answers the listener's path, the
// forwarder's host pid (0 if it never ran), whether it said it serves, the stand-in's ending and
// its log.
func startForwarder(t *testing.T, grant []byte, extra ...string) (string, int, <-chan bool, <-chan error, func() string) {
	t.Helper()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	openTree(t, binDir)

	bin := filepath.Join(binDir, "billet")

	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}

	if err := forkSafeWriteFile(bin, data, 0o755); err != nil {
		t.Fatal(err)
	}

	sock := filepath.Join(t.TempDir(), "forwarder.sock")

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}

	ul, ok := l.(*net.UnixListener)
	if !ok {
		t.Fatalf("a unix listener is a %T", l)
	}

	ul.SetUnlinkOnClose(false)

	lf, err := ul.File()
	if err != nil {
		t.Fatal(err)
	}

	_ = ul.Close()

	grantR, grantW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := grantW.Write(grant); err != nil {
		t.Fatal(err)
	}

	_ = grantW.Close()

	readyR, readyW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = readyR.Close() })

	passwd, group := testAccounts(t)

	args, err := json.Marshal(forwarderStandInArgs{Passwd: passwd, Group: group, Bin: bin, Extra: extra})
	if err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(t.TempDir(), "stderr")

	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = logFile.Close() }()

	cmd := exec.CommandContext(t.Context(), bin)
	cmd.Env = []string{asForwarderAgentEnv + "=" + string(args)}
	cmd.ExtraFiles = []*os.File{lf, grantR, readyW}
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWPID | unix.CLONE_NEWNS}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	_ = lf.Close()
	_ = grantR.Close()
	_ = readyW.Close()

	said := make(chan bool, 1)

	go func() {
		n, _ := readyR.Read(make([]byte, 1)) //nolint:errcheck // a pipe's end is its answer
		said <- n == 1
	}()

	exited := make(chan error, 1)
	done := make(chan struct{})

	go func() {
		exited <- cmd.Wait()
		close(done)
	}()

	t.Cleanup(func() {
		_ = cmd.Process.Kill() //nolint:errcheck // one that has ended has nothing to kill
		<-done
	})

	logOf := func() string {
		b, _ := os.ReadFile(logPath) //nolint:errcheck // what could be read

		return string(b)
	}

	// THE FORWARDER'S PID AS THE HOST NUMBERS IT: the stand-in's one child.
	pid := 0

	for deadline := time.Now().Add(10 * time.Second); pid == 0 && time.Now().Before(deadline); {
		children := childrenOf(cmd.Process.Pid)
		if len(children) == 1 {
			pid, _ = strconv.Atoi(children[0]) //nolint:errcheck // a pid the kernel wrote
		}

		select {
		case <-done:
			return sock, 0, said, exited, logOf
		default:
		}

		time.Sleep(20 * time.Millisecond)
	}

	return sock, pid, said, exited, logOf
}

// childrenOf is every child of pid, as the kernel lists them by the thread that forked each: the
// stand-in is a Go program, which forks on whichever of its threads runs the goroutine, so its
// main thread's own list alone missed a forwarder forked on another (CI, 2026-12-12).
func childrenOf(pid int) []string {
	tasks, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	if err != nil {
		return nil
	}

	var out []string

	for _, task := range tasks {
		out = append(out, strings.Fields(readFileOrEmpty(fmt.Sprintf("/proc/%d/task/%s/children", pid, task.Name())))...)
	}

	return out
}

// CHILDRENOF LISTS A CHILD FORKED ON A THREAD THAT IS NOT THE MAIN ONE, which the main thread's own
// list does not name: a Go program forked so in 874 of 1000 runs at GOMAXPROCS=4 on
// billet-testenv (2026-12-12). No root is needed.
func TestChildrenOfListsAChildForkedOnAnotherThread(t *testing.T) {
	t.Parallel()

	type forked struct {
		pid int
		err error
	}

	got := make(chan forked, 1)

	// A THREAD PROVED NOT TO BE THE MAIN ONE: a goroutine locked to the main thread is held there,
	// and another is tried, until one is locked elsewhere.
	var held []chan struct{}

	defer func() {
		for _, h := range held {
			close(h)
		}
	}()

	for {
		onMain := make(chan bool, 1)
		release := make(chan struct{})

		go func() {
			runtime.LockOSThread()

			if unix.Gettid() == os.Getpid() {
				onMain <- true
				<-release

				return
			}

			onMain <- false

			cmd := exec.Command("/bin/sleep", "5") //nolint:noctx // ended by the test
			if err := cmd.Start(); err != nil {
				got <- forked{err: err}

				return
			}

			got <- forked{pid: cmd.Process.Pid}

			_ = cmd.Wait() //nolint:errcheck // a child the test kills ends however it ends
		}()

		if <-onMain {
			held = append(held, release)

			continue
		}

		break
	}

	f := <-got
	if f.err != nil {
		t.Fatal(f.err)
	}

	defer func() { _ = syscall.Kill(f.pid, syscall.SIGKILL) }() //nolint:errcheck // one already ended has nothing to kill

	if !slices.Contains(childrenOf(os.Getpid()), strconv.Itoa(f.pid)) {
		t.Errorf("a child forked on another thread, %d, is not among %v", f.pid, childrenOf(os.Getpid()))
	}

	main := strings.Fields(readFileOrEmpty(fmt.Sprintf("/proc/%d/task/%d/children", os.Getpid(), os.Getpid())))
	if slices.Contains(main, strconv.Itoa(f.pid)) {
		t.Errorf("the main thread's own list names a child forked on another thread: the premise is wrong")
	}
}

// A MICROVM'S FORWARDER, STARTED AS ITS AGENT STARTS IT, CARRIES A CONNECTION TO THE PINNED
// GATEWAY UNREAD, NARROWED TO NOTHING: as root, a stand-in agent that is PID 1 of its own pid
// namespace starts `guest microvm forward`, handed its listener and the grant. It runs as
// billet-egress holding no capability in any set, with no new privileges and its filter; a
// connection to its listener reaches the gateway the grant pins over TLS, its preamble naming the
// session's credential before the bytes it carries, which come back unread.
func TestAMicroVMForwarderCarriesAConnectionToThePinnedGatewayNarrowedToNothing(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which starts the forwarder and narrows it")
	}

	gateway, identity, named := pinnedGateway(t)

	cred, err := microvmegress.NewCredential()
	if err != nil {
		t.Fatal(err)
	}

	grant, err := microvmegress.AppendGrant(nil, microvmegress.Grant{Credential: cred, Gateway: gateway, Identity: identity})
	if err != nil {
		t.Fatal(err)
	}

	sock, pid, said, exited, logOf := startForwarder(t, grant)
	if pid == 0 {
		t.Fatalf("the forwarder never ran:\n%s", logOf())
	}

	// ITS OWN WORD THAT IT SERVES, before anything is asked of it.
	select {
	case ok := <-said:
		if !ok {
			t.Fatalf("the forwarder never said it serves:\n%s", logOf())
		}
	case err := <-exited:
		t.Fatalf("the forwarder ended (%v):\n%s", err, logOf())
	case <-time.After(10 * time.Second):
		t.Fatalf("the forwarder never said it serves:\n%s", logOf())
	}

	c, err := (&net.Dialer{}).DialContext(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = c.Close() }()

	status := readFileOrEmpty(fmt.Sprintf("/proc/%d/status", pid))

	// ITS ENVIRONMENT IS ITS OWN, whatever started it: no traceback of the stage holding the
	// credential reaches the output the agent keeps for the node.
	if got, want := readFileOrEmpty(fmt.Sprintf("/proc/%d/environ", pid)), "GOTRACEBACK=none\x00"; got != want {
		t.Errorf("the narrowed forwarder's environment is %q, want %q", got, want)
	}

	for _, set := range []string{"CapEff", "CapPrm", "CapInh", "CapAmb", "CapBnd"} {
		if got := capabilityBits(t, status, set); got != 0 {
			t.Errorf("the forwarder's %s is %x, want none", set, got)
		}
	}

	for _, line := range []string{"NoNewPrivs:\t1", "Seccomp:\t2", "Seccomp_filters:\t1", fmt.Sprintf("Uid:\t%d", rootTestEgress.UID)} {
		if !strings.Contains(status, line) {
			t.Errorf("the forwarder's status has no %q:\n%s", line, status)
		}
	}

	sent := []byte("CONNECT example.com:443 HTTP/1.1\r\n\r\n")
	if _, err := c.Write(sent); err != nil {
		t.Fatal(err)
	}

	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck // a read past it fails below

	got := make([]byte, len(sent))
	if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, sent) {
		t.Errorf("through the forwarder: %q, %v; want %q\n%s", got, err, sent, logOf())
	}

	select {
	case n := <-named:
		if !n.Equal(cred) {
			t.Error("the gateway was named another credential")
		}
	case <-time.After(10 * time.Second):
		t.Error("the gateway was named no credential")
	}
}

// A FORWARDER WITHOUT A WHOLE GRANT, OR ITS NARROWING, SERVES NOTHING: no grant, one cut short, one
// with something after it, or a narrowed stage started without its first stage's narrowing,
// whatever its flag says.
func TestAMicroVMForwarderWithoutAWholeGrantServesNothing(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which starts the forwarder and narrows it")
	}

	gateway, identity, _ := pinnedGateway(t)

	cred, err := microvmegress.NewCredential()
	if err != nil {
		t.Fatal(err)
	}

	whole, err := microvmegress.AppendGrant(nil, microvmegress.Grant{Credential: cred, Gateway: gateway, Identity: identity})
	if err != nil {
		t.Fatal(err)
	}

	for why, c := range map[string]struct {
		grant []byte
		extra []string
		said  string
	}{
		"no grant":                        {nil, nil, "it ended first"},
		"a grant cut short":               {whole[:len(whole)-1], nil, "it ended first"},
		"something after the grant":       {append(bytes.Clone(whole), 0), nil, "something after it"},
		"a narrowed stage never narrowed": {whole, []string{"--narrowed"}, "not narrowed"},
	} {
		_, _, ready, exited, logOf := startForwarder(t, c.grant, c.extra...)

		select {
		case err := <-exited:
			if err == nil {
				t.Errorf("%s: the forwarder ended cleanly, as if it had served", why)
			}

			if !strings.Contains(logOf(), c.said) {
				t.Errorf("%s: the forwarder said:\n%s", why, logOf())
			}

			if <-ready {
				t.Errorf("%s: the forwarder said it serves", why)
			}
		case <-time.After(30 * time.Second):
			t.Errorf("%s: the forwarder was still running:\n%s", why, logOf())
		}
	}
}
