package guest

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/guestcgroup"
	"github.com/junioryono/billet/internal/guestmicrovm"
)

// The accounts a root test starts a MicroVM's engine as: the engine's, as the image has it, and
// daemon's for the browser account, a named account billet's test host runs nothing as (the
// engine finds the browser account by its name and refuses to serve while one of its processes
// runs), as the namespace's root test in guestbrowser has it.
var (
	rootTestEngine     = guestmicrovm.Account{UID: 65530, GID: 65529}
	rootTestBrowserFor = "daemon"
)

// rootTestBrowser is daemon's account, or the test is skipped.
func rootTestBrowser(t *testing.T) guestmicrovm.Account {
	t.Helper()

	u, err := user.Lookup(rootTestBrowserFor)
	if err != nil {
		t.Skipf("no %s account to stand for the browser's: %v", rootTestBrowserFor, err)
	}

	uid, uerr := strconv.ParseUint(u.Uid, 10, 32)
	gid, gerr := strconv.ParseUint(u.Gid, 10, 32)

	if uerr != nil || gerr != nil {
		t.Skipf("%s's ids: %v %v", rootTestBrowserFor, uerr, gerr)
	}

	return guestmicrovm.Account{UID: uint32(uid), GID: uint32(gid)}
}

// microvmEngine is a MicroVM's engine a root test started as the agent starts one: exited
// answers how it ended, once, and done closes when it has.
type microvmEngine struct {
	cmd     *exec.Cmd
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

// startMicroVMEngine starts this test binary as a MicroVM's engine exactly as the agent will:
// `guest browser serve --microvm` in the engine's own user and network namespace
// (guestmicrovm.NamespacedNetworkAttr), in the engine's leaf of a subtree delegated to it, handed
// its four listeners and the start word word on descriptors 3 to 7, with the relay's forwarder
// at forwarder.
func startMicroVMEngine(t *testing.T, word, forwarder string) *microvmEngine {
	t.Helper()

	browser := rootTestBrowser(t)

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
	}{{state, rootTestEngine}, {browserDir, browser}} {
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

	attr, err := guestmicrovm.NamespacedNetworkAttr(rootTestEngine, browser)
	if err != nil {
		t.Fatal(err)
	}

	attr.UseCgroupFD = true
	attr.CgroupFD = int(leaf.Fd())

	stderr := filepath.Join(t.TempDir(), "stderr")

	logFile, err := os.Create(stderr)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = logFile.Close() }()

	cmd := exec.CommandContext(t.Context(), bin, "guest", "browser", "serve", "--microvm", "--state", state, "--browser-dir", browserDir,
		"--launches", subtree, "--egress-socket", forwarder,
		"--browser-user", rootTestBrowserFor)
	handed = append(handed, wordR)

	cmd.Env = []string{}
	cmd.ExtraFiles = handed
	cmd.Stderr = logFile
	cmd.SysProcAttr = attr

	// THE START AND ITS WAIT ON ONE THREAD: the engine dies with the thread that started it.
	started := make(chan error, 1)
	exited := make(chan error, 1)
	done := make(chan struct{})

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		if err := cmd.Start(); err != nil {
			started <- err

			return
		}

		started <- nil
		exited <- cmd.Wait()
		close(done)
	}()

	if err := <-started; err != nil {
		t.Fatal(err)
	}

	for _, f := range handed {
		_ = f.Close()
	}

	e := &microvmEngine{cmd: cmd, control: filepath.Join(sockets, "control"), stderr: stderr, exited: exited, done: done}

	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM) //nolint:errcheck // one that has ended has nothing to signal

		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill() //nolint:errcheck // nor to kill
			<-done
		}

		_ = os.WriteFile(filepath.Join(subtree, "cgroup.kill"), []byte("1"), 0) //nolint:errcheck // gone already

		leaves, _ := os.ReadDir(filepath.Join(subtree, guestcgroup.Launches)) //nolint:errcheck // none, if it went
		for _, l := range leaves {
			_ = os.Remove(filepath.Join(subtree, guestcgroup.Launches, l.Name()))
		}

		for range 50 {
			if err := os.Remove(filepath.Join(subtree, guestcgroup.EngineLeaf)); err == nil || errors.Is(err, os.ErrNotExist) {
				break
			}

			time.Sleep(100 * time.Millisecond)
		}

		for _, d := range []string{guestcgroup.Launches, ""} {
			_ = os.Remove(filepath.Join(subtree, d))
		}
	})

	return e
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

// A MICROVM'S ENGINE, STARTED AS ITS AGENT STARTS IT, SERVES NARROWED AND RELAYS OUT: as root,
// this binary is started as `guest browser serve --microvm` in the engine's own user and network
// namespace and its leaf of a delegated subtree, handed its listeners and a start word. It
// raises its loopback, narrows itself, proves its namespace and network, and answers on its
// control listener; it holds only the capabilities to switch to the browser account and end its
// processes (no CAP_NET_ADMIN, none to hand a child), with no new privileges and a seccomp filter;
// from its network namespace nothing outside is reached, while its relay carries a connection to
// the forwarder's socket byte for byte under that filter.
func TestAMicroVMEngineStartedAsItsAgentStartsItServesNarrowedAndRelaysOut(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which makes the engine's namespaces and delegates its subtree")
	}

	e := startMicroVMEngine(t, "validate\n", forwarderStandIn(t))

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

	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", e.cmd.Process.Pid))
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

	for _, line := range []string{"NoNewPrivs:\t1", "Seccomp:\t2", fmt.Sprintf("Uid:\t%d", rootTestEngine.UID)} {
		if !strings.Contains(string(status), line) {
			t.Errorf("its status has no %q:\n%s", line, status)
		}
	}

	inNetns(t, e.cmd.Process.Pid, func() {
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

// AN ENGINE STARTED WITHOUT THE AGENT'S START WORD SERVES NOTHING: one the agent started before
// it proved anything (at /ready) has no word to read, and ends.
func TestAMicroVMEngineWithoutTheAgentsWordServesNothing(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which makes the engine's namespaces and delegates its subtree")
	}

	for _, word := range []string{"", "serve\n"} {
		e := startMicroVMEngine(t, word, forwarderStandIn(t))

		select {
		case err := <-e.exited:
			if err == nil {
				t.Errorf("an engine started with %q ended cleanly, as if it had served", word)
			}

			if !strings.Contains(e.log(t), "start word") {
				t.Errorf("an engine started with %q said:\n%s", word, e.log(t))
			}
		case <-time.After(30 * time.Second):
			t.Errorf("an engine started with %q was still running:\n%s", word, e.log(t))
		}
	}
}
