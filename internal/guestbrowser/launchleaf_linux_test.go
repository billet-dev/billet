//go:build linux

package guestbrowser

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/guestcgroup"
)

// A LAUNCH'S PROCESSES START AS THE ENGINE'S MODE SAYS: in a group of their own in a
// Firecracker guest, and in a MicroVM in a session of their own, cloned into the launch's leaf.
func TestALaunchsProcessesStartAsTheModeSays(t *testing.T) {
	t.Parallel()

	cred := &syscall.Credential{Uid: 65532, Gid: 65531}
	e := NewEngine(Config{})

	got := e.attr(&browser{}, cred)
	if !got.Setpgid || got.Setsid || got.UseCgroupFD || got.Credential != cred || got.Pdeathsig != syscall.SIGKILL {
		t.Errorf("a Firecracker guest's launch starts as %+v", got)
	}

	if err := e.makeLeaf(&browser{launch: "x"}); err != nil {
		t.Errorf("an engine without a subtree made a leaf: %v", err)
	}
}

// A MICROVM'S LAUNCH IS ENDED WHOLE BY ITS LEAF: as root, a subtree is delegated as an agent
// would; the engine's launch makes the launch's leaf and starts its display and its browser
// into it as the browser account, each leaving a process of its own behind, as Chrome's crash
// handler does, and the browser exiting at once, so the launch fails; its stop ends what is
// left, reaps what was handed to the engine as its subreaper, and removes the leaf, leaving the
// launches holding nothing and the engine no child.
func TestAMicroVMLaunchIsEndedWholeByItsLeaf(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which delegates the subtree")
	}

	var suffix [4]byte
	_, _ = rand.Read(suffix[:])

	dir, err := guestcgroup.Delegate("/sys/fs/cgroup", "billet-test-"+hex.EncodeToString(suffix[:]), 0, 0,
		guestcgroup.Limits{Pids: 64, MemoryBytes: 256 << 20, EnginePids: 64, EngineMemoryBytes: 64 << 20})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		leaves, _ := os.ReadDir(filepath.Join(dir, guestcgroup.Launches)) //nolint:errcheck // none, if it went

		for _, l := range leaves {
			leaf := filepath.Join(dir, guestcgroup.Launches, l.Name())
			_ = os.WriteFile(filepath.Join(leaf, "cgroup.kill"), []byte("1"), 0) //nolint:errcheck // a leaf already gone has nothing to kill

			for range 100 {
				if events, err := os.ReadFile(filepath.Join(leaf, "cgroup.events")); err != nil ||
					strings.Contains(string(events), "populated 0") {
					break
				}

				time.Sleep(20 * time.Millisecond)
			}

			_ = os.Remove(leaf)
		}

		for _, d := range []string{guestcgroup.Launches, guestcgroup.EngineLeaf, ""} {
			_ = os.Remove(filepath.Join(dir, d))
		}
	})

	asSubreaper(t)

	// THE DISPLAY: says it is :7, leaves a process of its own behind, and waits. THE BROWSER:
	// leaves one too, and exits.
	bin := filepath.Join(t.TempDir(), "xvfb")
	chrome := filepath.Join(filepath.Dir(bin), "chrome")

	for _, d := range []string{filepath.Dir(bin), filepath.Dir(filepath.Dir(bin))} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// BY THEIR PATHS: the browser's environment finds no program by name.
	leaves := "/usr/bin/setsid /usr/bin/sleep 1000 </dev/null >/dev/null 2>&1 &\n"
	if err := forkSafeWriteFile(bin, []byte("#!/bin/sh\necho 7 >&3\n"+leaves+"exec sleep 1000\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// THE BROWSER SAYS WHAT IT WAS STARTED WITH, one argument a line, where its account may write
	// (the test's temporary root was opened to it above).
	said := filepath.Join(t.TempDir(), "args")
	if err := os.Chmod(filepath.Dir(said), 0o777); err != nil {
		t.Fatal(err)
	}

	if err := forkSafeWriteFile(chrome, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+said+"'\n"+leaves+"exit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	launch, err := newLaunch()
	if err != nil {
		t.Fatal(err)
	}

	// THE LAUNCH'S TREE, the browser account's, made by the helper as a MicroVM's engine makes it.
	browserDir, helper := helperAndBrowserDir(t)

	e := NewEngine(Config{Chrome: chrome, Xvfb: bin, State: t.TempDir(), Launches: dir, MicroVM: true, BrowserDir: browserDir,
		Helper: helper, DevToolsPort: 9222, EgressPort: 9223})
	e.browser = ids{testAccount, testAccount}
	e.accountEnded = func(uint32) error { return nil }

	if err := e.runHelper(t.Context(), testAccount, testAccount, HelperMake, "launch-1", nil, nil); err != nil {
		t.Fatal(err)
	}

	work := filepath.Join(browserDir, "launch-1")
	home, profile := filepath.Join(work, "home"), filepath.Join(work, "profile")

	// THE REAP GOES ON UNTIL THE LEAF IS CHARGED FOR NOTHING: its first pass reaps nothing, so
	// only a reap asked again can leave the engine no child.
	reaps := 0
	e.reapOrphans = func() {
		reaps++
		if reaps > 1 {
			reapExited()
		}
	}

	b := &browser{clock: newStepClock(vmstatPath), id: validIdentity(), uid: testAccount, gid: testAccount,
		launch: launch, dir: work, home: home,
		profile: profile, exited: make(chan struct{}), reaped: make(chan struct{}), attached: map[string]string{},
		ready: map[string]bool{}, waiting: map[string]chan string{}, info: map[string]targetInfo{},
		order: map[string]uint64{}}

	// A MICROVM'S LAUNCH STARTS ITS PROCESSES in a session of their own, killed with the engine,
	// cloned into the launch's own leaf.
	probe := &browser{launch: "probe-" + launch[:8]}
	if err := e.makeLeaf(probe); err != nil {
		t.Fatal(err)
	}

	cred := &syscall.Credential{Uid: testAccount, Gid: testAccount}
	if got := e.attr(probe, cred); !got.Setsid || got.Setpgid || got.Pdeathsig != syscall.SIGKILL || !got.UseCgroupFD ||
		got.CgroupFD != probe.cg.FD() || got.Credential != cred {
		t.Errorf("a MicroVM's launch starts as %+v", got)
	}

	if err := probe.cg.Remove(); err != nil {
		t.Fatal(err)
	}

	if _, err := e.launch(t.Context(), b, Addition{}); !errors.Is(err, ErrStartFailed) {
		t.Fatalf("a launch whose browser exited at once: %v, want ErrStartFailed", err)
	}

	// ITS DEVTOOLS ON THE ENGINE'S FIXED PORT.
	if args, err := os.ReadFile(said); err != nil || !slices.Contains(strings.Split(string(args), "\n"), "--remote-debugging-port=9222") ||
		!slices.Contains(strings.Split(string(args), "\n"), "--proxy-server=http://127.0.0.1:9223") {
		t.Errorf("the browser was started with %q, %v; want the fixed port and the relay as its proxy", args, err)
	}

	// THE LEAF HOLDS WHAT THE LAUNCH LEFT, and nothing of it is outside: the launches count
	// exactly what the leaf does.
	leaf := filepath.Join(dir, guestcgroup.Launches, launch)
	if procs := strings.Fields(readTrimmed(t, filepath.Join(leaf, "cgroup.procs"))); len(procs) < 3 {
		t.Fatalf("the launch's leaf holds %v, want its display and what both left", procs)
	}

	if !e.stopProcesses(t.Context(), b) {
		t.Fatal("the launch was not proved ended")
	}

	if reaps < 2 {
		t.Errorf("the launch was reaped %d times, want until its leaf was charged for nothing", reaps)
	}

	// AND A STOP ASKED AGAIN, as of a launch kept, finds it ended: its leaf is gone, not asked
	// again.
	if !e.processesEnded(t.Context(), b) {
		t.Error("a launch already proved ended was not when asked again")
	}

	if _, err := os.Stat(leaf); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the launch's leaf is still there: %v", err)
	}

	if got := readTrimmed(t, filepath.Join(dir, guestcgroup.Launches, "pids.current")); got != "0" {
		t.Errorf("the launches still hold %s processes", got)
	}

	// NOTHING LEFT TO REAP: the process the display left came to the engine, which reaped it.
	var ws unix.WaitStatus
	if pid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil); !errors.Is(err, unix.ECHILD) {
		t.Errorf("the engine still has a child to reap: %d, %v", pid, err)
	}
}

// A FIRECRACKER GUEST'S LAUNCH IS ENDED WHOLE BY ITS LEAF TOO (#2156): an engine given a subtree
// and no MicroVM, its launch's tree the account's as its prepare leaves one (made here by the test,
// in a subtree laid out as Delegate lays one, which Adopt's is too), writes its display's cookie
// itself and starts its display and its browser into the
// launch's leaf as the browser account, each leaving a process behind, the browser exiting at once;
// its stop ends what is left, reaps it and removes the leaf, and the browser was started with no
// MicroVM's relay as its proxy.
func TestAFirecrackerLaunchIsEndedWholeByItsLeaf(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which delegates the subtree")
	}

	var suffix [4]byte
	_, _ = rand.Read(suffix[:])

	dir, err := guestcgroup.Delegate("/sys/fs/cgroup", "billet-test-"+hex.EncodeToString(suffix[:]), 0, 0,
		guestcgroup.Limits{Pids: 64, MemoryBytes: 256 << 20, EnginePids: 64, EngineMemoryBytes: 64 << 20})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		leaves, _ := os.ReadDir(filepath.Join(dir, guestcgroup.Launches)) //nolint:errcheck // none, if it went

		for _, l := range leaves {
			leaf := filepath.Join(dir, guestcgroup.Launches, l.Name())
			_ = os.WriteFile(filepath.Join(leaf, "cgroup.kill"), []byte("1"), 0) //nolint:errcheck // a leaf already gone has nothing to kill

			for range 100 {
				if events, err := os.ReadFile(filepath.Join(leaf, "cgroup.events")); err != nil ||
					strings.Contains(string(events), "populated 0") {
					break
				}

				time.Sleep(20 * time.Millisecond)
			}

			_ = os.Remove(leaf)
		}

		for _, d := range []string{guestcgroup.Launches, guestcgroup.EngineLeaf, ""} {
			_ = os.Remove(filepath.Join(dir, d))
		}
	})

	asSubreaper(t)

	bin := filepath.Join(t.TempDir(), "xvfb")
	chrome := filepath.Join(filepath.Dir(bin), "chrome")

	for _, d := range []string{filepath.Dir(bin), filepath.Dir(filepath.Dir(bin))} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// BY THEIR PATHS: the browser's environment finds no program by name.
	leaves := "/usr/bin/setsid /usr/bin/sleep 1000 </dev/null >/dev/null 2>&1 &\n"
	if err := forkSafeWriteFile(bin, []byte("#!/bin/sh\necho 7 >&3\n"+leaves+"exec sleep 1000\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	said := filepath.Join(t.TempDir(), "args")
	if err := os.Chmod(filepath.Dir(said), 0o777); err != nil {
		t.Fatal(err)
	}

	if err := forkSafeWriteFile(chrome, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+said+"'\n"+leaves+"exit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	launch, err := newLaunch()
	if err != nil {
		t.Fatal(err)
	}

	e := NewEngine(Config{Chrome: chrome, Xvfb: bin, State: t.TempDir(), Launches: dir})
	e.accountEnded = func(uint32) error { return nil }

	// THE LAUNCH'S TREE, the account's, as a fork's engine's prepare leaves it.
	work := filepath.Join(t.TempDir(), "launch-1")
	home, profile := filepath.Join(work, "home"), filepath.Join(work, "profile")

	for _, d := range []string{filepath.Dir(work), work, home, profile} {
		if err := os.MkdirAll(d, 0o755); err != nil || os.Chown(d, testAccount, testAccount) != nil {
			t.Fatalf("make %s for the account: %v", d, err)
		}
	}

	b := &browser{clock: newStepClock(vmstatPath), id: validIdentity(), uid: testAccount, gid: testAccount,
		launch: launch, dir: work, home: home,
		profile: profile, exited: make(chan struct{}), reaped: make(chan struct{}), attached: map[string]string{},
		ready: map[string]bool{}, waiting: map[string]chan string{}, info: map[string]targetInfo{},
		order: map[string]uint64{}}

	if _, err := e.launch(t.Context(), b, Addition{}); !errors.Is(err, ErrStartFailed) {
		t.Fatalf("a launch whose browser exited at once: %v, want ErrStartFailed", err)
	}

	if args, err := os.ReadFile(said); err != nil || strings.Contains(string(args), "--proxy-server") {
		t.Errorf("the browser was started with %q, %v; want no MicroVM's relay as its proxy", args, err)
	}

	leaf := filepath.Join(dir, guestcgroup.Launches, launch)
	if procs := strings.Fields(readTrimmed(t, filepath.Join(leaf, "cgroup.procs"))); len(procs) < 3 {
		t.Fatalf("the launch's leaf holds %v, want its display and what both left", procs)
	}

	if !e.stopProcesses(t.Context(), b) {
		t.Fatal("the launch was not proved ended")
	}

	if _, err := os.Stat(leaf); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the launch's leaf is still there: %v", err)
	}

	if got := readTrimmed(t, filepath.Join(dir, guestcgroup.Launches, "pids.current")); got != "0" {
		t.Errorf("the launches still hold %s processes", got)
	}

	var ws unix.WaitStatus
	if pid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil); !errors.Is(err, unix.ECHILD) {
		t.Errorf("the engine still has a child to reap: %d, %v", pid, err)
	}
}

func readTrimmed(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return strings.TrimSpace(string(data))
}

// A LEAF NOT PROVED EMPTY IS NO END: a launch's leaf whose state cannot be read (here, one
// removed under the engine) leaves the launch unproved, whatever else ended, so it is kept for a
// stop asked again rather than taken as over.
func TestALeafNotProvedEmptyIsNoEnd(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which delegates the subtree")
	}

	var suffix [4]byte
	_, _ = rand.Read(suffix[:])

	dir, err := guestcgroup.Delegate("/sys/fs/cgroup", "billet-test-"+hex.EncodeToString(suffix[:]), 0, 0,
		guestcgroup.Limits{Pids: 64, MemoryBytes: 256 << 20, EnginePids: 64, EngineMemoryBytes: 64 << 20})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		for _, d := range []string{guestcgroup.Launches, guestcgroup.EngineLeaf, ""} {
			_ = os.Remove(filepath.Join(dir, d))
		}
	})

	launch, err := newLaunch()
	if err != nil {
		t.Fatal(err)
	}

	asSubreaper(t)

	e := NewEngine(Config{State: t.TempDir(), Launches: dir})
	e.accountEnded = func(uint32) error { return nil }
	e.reapOrphans = func() {}
	b := &browser{uid: testAccount, gid: testAccount, launch: launch}

	if err := e.makeLeaf(b); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(filepath.Join(dir, guestcgroup.Launches, launch)); err != nil {
		t.Fatal(err)
	}

	if e.processesEnded(t.Context(), b) {
		t.Error("a launch whose leaf could not be read was taken as ended")
	}
}

// A LEAF THE KERNEL WILL NOT REMOVE IS NO END: an empty leaf holding a cgroup of its own is
// refused its removal, so the launch is unproved even though nothing of it runs.
func TestALeafThatCannotBeRemovedIsNoEnd(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which delegates the subtree")
	}

	var suffix [4]byte
	_, _ = rand.Read(suffix[:])

	dir, err := guestcgroup.Delegate("/sys/fs/cgroup", "billet-test-"+hex.EncodeToString(suffix[:]), 0, 0,
		guestcgroup.Limits{Pids: 64, MemoryBytes: 256 << 20, EnginePids: 64, EngineMemoryBytes: 64 << 20})
	if err != nil {
		t.Fatal(err)
	}

	launch, err := newLaunch()
	if err != nil {
		t.Fatal(err)
	}

	nested := filepath.Join(dir, guestcgroup.Launches, launch, "nested")

	t.Cleanup(func() {
		for _, d := range []string{nested, filepath.Dir(nested), filepath.Join(dir, guestcgroup.Launches),
			filepath.Join(dir, guestcgroup.EngineLeaf), dir} {
			_ = os.Remove(d)
		}
	})

	asSubreaper(t)

	e := NewEngine(Config{State: t.TempDir(), Launches: dir})
	e.accountEnded = func(uint32) error { return nil }
	e.reapOrphans = func() {}
	b := &browser{uid: testAccount, gid: testAccount, launch: launch}

	if err := e.makeLeaf(b); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}

	if e.processesEnded(t.Context(), b) {
		t.Error("a launch whose leaf the kernel would not remove was taken as ended")
	}
}

// asSubreaper makes the test's process a child subreaper, as ServeOn makes a MicroVM's engine,
// until the test ends.
func asSubreaper(t *testing.T) {
	t.Helper()

	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 0, 0, 0, 0) }) //nolint:errcheck // the test ends either way
}

// A LEAF WHOSE CHARGE CANNOT BE READ IS NO END: with the pids controller taken from the
// launches, a leaf has no pids.current, so what its launch left cannot be shown reaped, and the
// launch is unproved.
func TestALeafWhoseChargeCannotBeReadIsNoEnd(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which delegates the subtree")
	}

	var suffix [4]byte
	_, _ = rand.Read(suffix[:])

	dir, err := guestcgroup.Delegate("/sys/fs/cgroup", "billet-test-"+hex.EncodeToString(suffix[:]), 0, 0,
		guestcgroup.Limits{Pids: 64, MemoryBytes: 256 << 20, EnginePids: 64, EngineMemoryBytes: 64 << 20})
	if err != nil {
		t.Fatal(err)
	}

	launch, err := newLaunch()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		for _, d := range []string{filepath.Join(guestcgroup.Launches, launch), guestcgroup.Launches,
			guestcgroup.EngineLeaf, ""} {
			_ = os.Remove(filepath.Join(dir, d))
		}
	})

	asSubreaper(t)

	e := NewEngine(Config{State: t.TempDir(), Launches: dir})
	e.accountEnded = func(uint32) error { return nil }
	e.reapOrphans = func() {}
	b := &browser{uid: testAccount, gid: testAccount, launch: launch}

	if err := e.makeLeaf(b); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, guestcgroup.Launches, "cgroup.subtree_control"), []byte("-pids"), 0); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(dir, guestcgroup.Launches, launch, "pids.current")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the leaf's pids.current is still there: %v", err)
	}

	if e.processesEnded(t.Context(), b) {
		t.Error("a launch whose leaf's charge could not be read was taken as ended")
	}
}

// AN ENGINE SAYS ITS LAUNCHES ARE IN LEAVES WHERE IT WAS GIVEN A SUBTREE, AND SWEPT WHERE NOT (#2156),
// a MicroVM's or a Firecracker guest's alike.
func TestAnEngineSaysItsModeByTheSubtreeItWasGiven(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		cfg  Config
		want LaunchMode
	}{
		{Config{Launches: "/sys/fs/cgroup/system.slice/billet-guest-browser.service"}, LaunchesInLeaves},
		{Config{Launches: "/sys/fs/cgroup/billet-browser", MicroVM: true}, LaunchesInLeaves},
		{Config{}, LaunchesSwept},
	} {
		if got := NewEngine(c.cfg).LaunchMode(); got != c.want {
			t.Errorf("an engine given %q says %q, want %q", c.cfg.Launches, got, c.want)
		}
	}
}

// AN ENGINE THAT IS NOT ITS LAUNCHES' SUBREAPER MAKES NO LEAF: what a launch left would go to an
// agent that never reaps it, and no stop could be proved.
func TestAnEngineThatIsNotASubreaperMakesNoLeaf(t *testing.T) {
	var subreaper int32
	if _, _, errno := unix.Syscall(unix.SYS_PRCTL, unix.PR_GET_CHILD_SUBREAPER,
		uintptr(unsafe.Pointer(&subreaper)), 0); errno != 0 || subreaper != 0 {
		t.Skipf("the test's process is a subreaper already: %d, %v", subreaper, errno)
	}

	e := NewEngine(Config{Launches: t.TempDir()})
	if err := e.makeLeaf(&browser{launch: "x"}); !errors.Is(err, errNotSubreaper) {
		t.Errorf("an engine that is not a subreaper: %v, want errNotSubreaper", err)
	}
}
