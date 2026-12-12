package guest

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/guestcgroup"
	"github.com/billet-dev/billet/internal/guestmicrovm"
)

// The accounts a root test starts a MicroVM's engine as: the engine's and the browser's, as the
// image has them, the browser account named billet-browser in a passwd and group of the test's
// own that the stand-in agent mounts over the host's in a mount namespace of its own.
var (
	rootTestEngine  = guestmicrovm.Account{UID: 65530, GID: 65529}
	rootTestBrowser = guestmicrovm.Account{UID: 4251, GID: 4251}
	rootTestEgress  = guestmicrovm.Account{UID: 65528, GID: 65527}
)

// asAgentEnv, set, makes this test binary a stand-in for a MicroVM's agent: PID 1 of a pid
// namespace of its own, which starts the engine as the agent will and ends as the engine does.
const asAgentEnv = "BILLET_TEST_MICROVM_AGENT"

// agentStandIn is what the test hands its stand-in agent, as JSON in asAgentEnv.
type agentStandIn struct {
	Passwd, Group string
	Bin           string
	Args          []string
}

// runAgentStandIn is the stand-in agent: it mounts the test's accounts over the host's in its
// own mount namespace, starts the engine (guestmicrovm.NamespacedNetworkAttr, in the leaf on
// descriptor 8, handed descriptors 3 to 7 as its own 3 to 7), and exits as the engine does.
func runAgentStandIn() int {
	var a agentStandIn
	if err := json.Unmarshal([]byte(os.Getenv(asAgentEnv)), &a); err != nil {
		fmt.Fprintln(os.Stderr, "agent stand-in:", err)

		return 2
	}

	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		fmt.Fprintln(os.Stderr, "agent stand-in: make its mounts its own:", err)

		return 2
	}

	// ITS OWN /proc, as a MicroVM's agent has: the host's numbers no process of this pid namespace as
	// it numbers them, so a child's id maps would be written to another's.
	if err := unix.Mount("proc", "/proc", "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
		fmt.Fprintln(os.Stderr, "agent stand-in: mount its /proc:", err)

		return 2
	}

	for _, m := range [][2]string{{a.Passwd, "/etc/passwd"}, {a.Group, "/etc/group"}} {
		if err := unix.Mount(m[0], m[1], "", unix.MS_BIND, ""); err != nil {
			fmt.Fprintln(os.Stderr, "agent stand-in: mount the test's accounts:", err)

			return 2
		}
	}

	attr, err := guestmicrovm.NamespacedNetworkAttr(rootTestEngine, rootTestBrowser)
	if err != nil {
		fmt.Fprintln(os.Stderr, "agent stand-in:", err)

		return 2
	}

	attr.UseCgroupFD, attr.CgroupFD = true, 8

	var handed []*os.File
	for fd := uintptr(3); fd <= 7; fd++ {
		handed = append(handed, os.NewFile(fd, "handed"))
	}

	// THE LEAF IS ITS OWN, never the engine's: the agent hands it nothing past descriptor 7.
	unix.CloseOnExec(8)

	cmd := exec.Command(a.Bin, a.Args...) //nolint:noctx // the stand-in lives exactly as long as the engine
	cmd.Env = []string{}
	cmd.ExtraFiles = handed
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = attr

	// THE START AND ITS WAIT ON ONE THREAD, as the agent's: the engine started with a death
	// signal of its parent thread's would die with it.
	runtime.LockOSThread()

	if err := cmd.Run(); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return exit.ExitCode()
		}

		fmt.Fprintln(os.Stderr, "agent stand-in: the engine:", err)

		return 2
	}

	return 0
}

// microvmEngine is a MicroVM's engine a root test started through its stand-in agent: pid is the
// engine's own, as the host numbers it; exited answers how the stand-in (and so the engine)
// ended, once, and done closes when it has.
type microvmEngine struct {
	pid     int
	control string
	stderr  string
	exited  chan error
	done    chan struct{}
}

// openTree makes a test's temporary directory and the one above it passable by any account, as
// an image's paths are; never the temporary root itself, which is the host's.
func openTree(t *testing.T, dir string) {
	t.Helper()

	for _, d := range []string{dir, filepath.Dir(dir)} {
		if d == os.TempDir() || d == "/" {
			t.Fatalf("%s is the host's temporary root, not the test's", d)
		}

		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// testAccounts writes a passwd and a group naming billet-browser and billet-engine, ahead of the
// host's own, so they are the ones a lookup by those names finds on a host that has accounts of
// the names too.
func testAccounts(t *testing.T) (string, string) {
	t.Helper()

	dir := t.TempDir()
	openTree(t, dir)

	write := func(name, host, line string) string {
		base, err := os.ReadFile(host)
		if err != nil {
			t.Fatal(err)
		}

		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, append([]byte(line), base...), 0o644); err != nil {
			t.Fatal(err)
		}

		return path
	}

	return write("passwd", "/etc/passwd", fmt.Sprintf("%s:x:%d:%d::/nonexistent:/usr/sbin/nologin\n"+
			"%s:x:%d:%d::/nonexistent:/usr/sbin/nologin\n%s:x:%d:%d::/nonexistent:/usr/sbin/nologin\n",
			defaultBrowserUser, rootTestBrowser.UID, rootTestBrowser.GID, microvmEngineUser, rootTestEngine.UID,
			rootTestEngine.GID, microvmForwarderUser, rootTestEgress.UID, rootTestEgress.GID)),
		write("group", "/etc/group", fmt.Sprintf("%s:x:%d:\n%s:x:%d:\n%s:x:%d:\n", defaultBrowserUser, rootTestBrowser.GID,
			microvmEngineUser, rootTestEngine.GID, microvmForwarderUser, rootTestEgress.GID))
}

// startMicroVMEngine starts this test binary as a MicroVM's engine exactly as the agent will,
// through a stand-in agent that is PID 1 of its own pid namespace: `guest browser serve
// --microvm` (and extra) in the engine's own user and network namespace, in the engine's leaf of
// a subtree delegated to it, handed its four listeners and the start word word on descriptors 3
// to 7, with the relay's forwarder at forwarder.
func startMicroVMEngine(t *testing.T, word, forwarder string, extra ...string) *microvmEngine {
	t.Helper()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	// THE ENGINE EXECS /proc/self/exe, which must be a file its account may read and run.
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

	var suffix [4]byte
	_, _ = rand.Read(suffix[:])

	subtree, err := guestcgroup.Delegate("/sys/fs/cgroup", "billet-test-"+hex.EncodeToString(suffix[:]),
		int(rootTestEngine.UID), int(rootTestEngine.GID),
		guestcgroup.Limits{Pids: 64, MemoryBytes: 256 << 20, EnginePids: 64, EngineMemoryBytes: 256 << 20})
	if err != nil {
		t.Fatal(err)
	}

	// REMOVED WHATEVER BECOMES OF THE START, every process in it ended first. Registered before
	// anything is started, so it runs after the stand-in's own cleanup (cleanups run last first).
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(subtree, "cgroup.kill"), []byte("1"), 0) //nolint:errcheck // gone already

		leaves, _ := os.ReadDir(filepath.Join(subtree, guestcgroup.Launches)) //nolint:errcheck // none, if it went
		for _, l := range leaves {
			_ = os.Remove(filepath.Join(subtree, guestcgroup.Launches, l.Name()))
		}

		for i := range 50 {
			err := os.Remove(filepath.Join(subtree, guestcgroup.EngineLeaf))
			if err == nil || errors.Is(err, os.ErrNotExist) {
				break
			}

			if i == 49 {
				t.Logf("the engine's leaf %s could not be removed: %v", subtree, err)
			}

			time.Sleep(100 * time.Millisecond)
		}

		for _, d := range []string{guestcgroup.Launches, ""} {
			_ = os.Remove(filepath.Join(subtree, d))
		}
	})

	leaf, err := os.Open(filepath.Join(subtree, guestcgroup.EngineLeaf))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = leaf.Close() }()

	// THE ENGINE'S STATE IS ITS OWN, the browser's directory the browser account's.
	state, browserDir := t.TempDir(), t.TempDir()
	openTree(t, state)
	openTree(t, browserDir)

	for _, d := range []struct {
		path string
		who  guestmicrovm.Account
	}{{state, rootTestEngine}, {browserDir, rootTestBrowser}} {
		if err := os.Chown(d.path, int(d.who.UID), int(d.who.GID)); err != nil || os.Chmod(d.path, 0o700) != nil {
			t.Fatal(err)
		}
	}

	// THE FOUR LISTENERS, made as the agent makes them, in a directory only root enters: their
	// paths outlive this test's copies, which it closes once the engine holds them.
	sockets := t.TempDir()

	var handed []*os.File

	for _, name := range []string{"control", "cdp", "view", "input"} {
		l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(sockets, name))
		if err != nil {
			t.Fatal(err)
		}

		ul, ok := l.(*net.UnixListener)
		if !ok {
			t.Fatalf("a unix listener is a %T", l)
		}

		ul.SetUnlinkOnClose(false)

		f, err := ul.File()
		if err != nil {
			t.Fatal(err)
		}

		_ = ul.Close()
		handed = append(handed, f)
	}

	wordR, wordW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := wordW.WriteString(word); err != nil {
		t.Fatal(err)
	}

	_ = wordW.Close()

	handed = append(handed, wordR, leaf)

	passwd, group := testAccounts(t)

	standIn, err := json.Marshal(agentStandIn{Passwd: passwd, Group: group, Bin: bin, Args: append([]string{
		"guest", "browser", "serve", "--microvm", "--state", state, "--browser-dir", browserDir,
		"--launches", subtree, "--egress-socket", forwarder,
	}, extra...)})
	if err != nil {
		t.Fatal(err)
	}

	stderr := filepath.Join(t.TempDir(), "stderr")

	logFile, err := os.Create(stderr)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = logFile.Close() }()

	cmd := exec.CommandContext(t.Context(), bin)
	cmd.Env = []string{asAgentEnv + "=" + string(standIn)}
	cmd.ExtraFiles = handed
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWPID | unix.CLONE_NEWNS}

	exited := make(chan error, 1)
	done := make(chan struct{})

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	go func() {
		exited <- cmd.Wait()
		close(done)
	}()

	for _, f := range handed {
		_ = f.Close()
	}

	t.Cleanup(func() {
		_ = cmd.Process.Kill() //nolint:errcheck // one that has ended has nothing to kill
		<-done
	})

	e := &microvmEngine{control: filepath.Join(sockets, "control"), stderr: stderr, exited: exited, done: done}

	// THE ENGINE'S PID AS THE HOST NUMBERS IT: the one process in its leaf.
	for deadline := time.Now().Add(10 * time.Second); e.pid == 0 && time.Now().Before(deadline); {
		if procs := strings.Fields(readFileOrEmpty(filepath.Join(subtree, guestcgroup.EngineLeaf, "cgroup.procs"))); len(procs) == 1 {
			e.pid, _ = strconv.Atoi(procs[0]) //nolint:errcheck // a pid the kernel wrote
		}

		select {
		case <-done:
			return e
		default:
		}

		time.Sleep(20 * time.Millisecond)
	}

	return e
}

func readFileOrEmpty(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}

	return string(b)
}

func (e *microvmEngine) log(t *testing.T) string {
	t.Helper()

	b, err := os.ReadFile(e.stderr)
	if err != nil {
		return "(its log could not be read: " + err.Error() + ")"
	}

	return string(b)
}

// forwarderStandIn is the agent's forwarder as the relay reaches it: a Unix socket in a
// directory the engine's group may pass, echoing what it is sent.
func forwarderStandIn(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	openTree(t, dir)

	if err := os.Chown(dir, 0, int(rootTestEngine.GID)); err != nil || os.Chmod(dir, 0o710) != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "forwarder.sock")

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = l.Close() })

	if err := os.Chown(path, 0, int(rootTestEngine.GID)); err != nil || os.Chmod(path, 0o660) != nil {
		t.Fatal(err)
	}

	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}

			go func() {
				defer func() { _ = c.Close() }()

				_, _ = io.Copy(c, c) //nolint:errcheck // the echo ends with its client
			}()
		}
	}()

	return path
}

// inNetns runs f on a thread in pid's network namespace, then puts the thread back: every
// socket f makes is in that namespace.
func inNetns(t *testing.T, pid int, f func()) {
	t.Helper()

	done := make(chan struct{})

	go func() {
		defer close(done)

		runtime.LockOSThread()

		own, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			t.Error(err)

			return
		}

		defer func() { _ = own.Close() }()

		theirs, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", pid))
		if err != nil {
			t.Error(err)

			return
		}

		defer func() { _ = theirs.Close() }()

		if err := unix.Setns(int(theirs.Fd()), unix.CLONE_NEWNET); err != nil {
			t.Error(err)

			return
		}

		f()

		// PUT BACK, or the thread ends with the goroutine rather than serve another in a
		// namespace not its process's.
		if err := unix.Setns(int(own.Fd()), unix.CLONE_NEWNET); err != nil {
			t.Error(err)

			return
		}

		runtime.UnlockOSThread()
	}()

	<-done
}

// capabilityBits reads a /proc/<pid>/status capability line as its bits.
func capabilityBits(t *testing.T, status, name string) uint64 {
	t.Helper()

	for _, line := range strings.Split(status, "\n") {
		if v, ok := strings.CutPrefix(line, name+":"); ok {
			bits, err := strconv.ParseUint(strings.TrimSpace(v), 16, 64)
			if err != nil {
				t.Fatal(err)
			}

			return bits
		}
	}

	t.Fatalf("no %s in its status", name)

	return 0
}

// A MICROVM'S ENGINE, STARTED AS ITS AGENT STARTS IT, SERVES NARROWED AND RELAYS OUT: as root, a
// stand-in agent that is PID 1 of its own pid namespace starts this binary as `guest browser
// serve --microvm` in the engine's own user and network namespace and its leaf of a delegated
// subtree, handed its listeners and a start word. It raises its loopback, narrows itself (its
// parent PID 1, as a MicroVM's agent is), proves the narrowing, its namespace and its network,
// and answers on its control listener; it holds only the capabilities to switch to the browser
// account and end its processes (no CAP_NET_ADMIN, none to hand a child), with no new privileges
// and one seccomp filter; from its network namespace nothing outside is reached, while its relay
// carries a connection to the forwarder's socket byte for byte under that filter.
func TestAMicroVMEngineStartedAsItsAgentStartsItServesNarrowedAndRelaysOut(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which makes the engine's namespaces and delegates its subtree")
	}

	e := startMicroVMEngine(t, "validate\n", forwarderStandIn(t))
	if e.pid == 0 {
		t.Fatalf("the engine never ran in its leaf:\n%s", e.log(t))
	}

	var report guestbrowser.Report

	for deadline := time.Now().Add(30 * time.Second); ; {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", e.control)
		if err == nil {
			report, err = guestbrowser.Status(t.Context(), conn)
			_ = conn.Close()

			if err == nil {
				break
			}
		}

		select {
		case err := <-e.exited:
			t.Fatalf("the engine ended (%v) before it answered:\n%s", err, e.log(t))
		default:
		}

		if time.Now().After(deadline) {
			t.Fatalf("the engine never answered on its control listener: %v\n%s", err, e.log(t))
		}

		time.Sleep(100 * time.Millisecond)
	}

	if report.State != guestbrowser.StateIdle {
		t.Errorf("the engine reports %+v, want idle", report)
	}

	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", e.pid))
	if err != nil {
		t.Fatal(err)
	}

	switchOnly := uint64(1)<<unix.CAP_SETUID | 1<<unix.CAP_SETGID | 1<<unix.CAP_KILL

	for _, set := range []struct {
		name string
		want uint64
	}{{"CapEff", switchOnly}, {"CapPrm", switchOnly}, {"CapInh", 0}, {"CapAmb", 0}, {"CapBnd", switchOnly}} {
		if got := capabilityBits(t, string(status), set.name); got != set.want {
			t.Errorf("its %s is %x, want %x", set.name, got, set.want)
		}
	}

	for _, line := range []string{"NoNewPrivs:\t1", "Seccomp:\t2", "Seccomp_filters:\t1", fmt.Sprintf("Uid:\t%d", rootTestEngine.UID)} {
		if !strings.Contains(string(status), line) {
			t.Errorf("its status has no %q:\n%s", line, status)
		}
	}

	inNetns(t, e.pid, func() {
		// NOTHING OUTSIDE IS REACHED from its namespace.
		if c, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(t.Context(), "tcp", "1.1.1.1:443"); err == nil {
			_ = c.Close()

			t.Error("an address outside was reached from the engine's network namespace")
		} else if !errors.Is(err, syscall.ENETUNREACH) {
			t.Errorf("an address outside: %v, want it unreachable", err)
		}

		// THE RELAY CARRIES A CONNECTION TO THE FORWARDER, byte for byte.
		c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", "127.0.0.1:9223")
		if err != nil {
			t.Errorf("the relay: %v\n%s", err, e.log(t))

			return
		}

		defer func() { _ = c.Close() }()

		sent := []byte("CONNECT example.com:443 HTTP/1.1\r\n\r\n")
		if _, err := c.Write(sent); err != nil {
			t.Error(err)

			return
		}

		_ = c.SetReadDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck // a read past it fails below

		got := make([]byte, len(sent))
		if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, sent) {
			t.Errorf("through the relay: %q, %v; want %q\n%s", got, err, sent, e.log(t))
		}
	})
}

// (Run where a filter of the host's own is inherited, a container's default profile, every start
// here is refused for its second filter, failing closed.)
//
// AN ENGINE THE AGENT DID NOT START AS IT STARTS ONE SERVES NOTHING: one with no start word, or
// another word (one the agent started before it proved anything, at /ready, has none to read),
// and a narrowed stage started without its first stage's narrowing, whatever its flag says.
func TestAMicroVMEngineNotStartedAsItsAgentStartsItServesNothing(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which makes the engine's namespaces and delegates its subtree")
	}

	for _, c := range []struct {
		why, word, said string
		extra           []string
	}{
		{"no start word", "", "start word", nil},
		{"another word", "serve\n", "start word", nil},
		{"a narrowed stage never narrowed", "validate\n", "not narrowed", []string{"--narrowed"}},
	} {
		e := startMicroVMEngine(t, c.word, forwarderStandIn(t), c.extra...)

		select {
		case err := <-e.exited:
			if err == nil {
				t.Errorf("%s: it ended cleanly, as if it had served", c.why)
			}

			if !strings.Contains(e.log(t), c.said) {
				t.Errorf("%s: it said:\n%s", c.why, e.log(t))
			}
		case <-time.After(30 * time.Second):
			t.Errorf("%s: it was still running:\n%s", c.why, e.log(t))
		}
	}
}
