//go:build linux

package guestcgroup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The engine's account in the root test, the variable that makes the test binary the engine, and
// the cgroup v2 mount the tests delegate under.
const (
	engineUID, engineGID = 65530, 65529
	asEngine             = "BILLET_GUESTCGROUP_ENGINE"
	mount                = "/sys/fs/cgroup"
)

// limits are the root test's: a launch of 20 processes, the engine 20 more.
var limits = Limits{Pids: 20, MemoryBytes: 256 << 20, EnginePids: 20, EngineMemoryBytes: 64 << 20}

func TestMain(m *testing.M) {
	if dir := os.Getenv(asEngine); dir != "" {
		engine(dir)
		os.Exit(0)
	}

	if os.Getenv(asNamespaceAgent) != "" {
		namespaceAgent()
		os.Exit(0)
	}

	if os.Getenv(asAdopter) != "" {
		adopter()
		os.Exit(0)
	}

	os.Exit(m.Run())
}

func errText(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, os.ErrPermission):
		return "permission denied"
	case errors.Is(err, syscall.EBUSY):
		return "busy"
	case errors.Is(err, syscall.EOPNOTSUPP):
		return "not supported"
	default:
		return err.Error()
	}
}

// engine is the test binary as the engine, in its leaf: it makes a launch, starts a fork loop
// into it, tries every way out of the launch's limits, ends it and removes it, printing each.
func engine(subtree string) {
	l, err := NewLaunch(subtree, "launch-1")
	fmt.Println("new launch:", errText(err))

	if err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	loop := exec.CommandContext(ctx, "/bin/sh", "-c", "while :; do sleep 100 & done")
	loop.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: l.FD(), Setsid: true}
	fmt.Println("start into the launch:", errText(loop.Start()))

	time.Sleep(time.Second)

	populated, err := l.Populated()
	fmt.Println("populated while running:", populated, errText(err))

	// THE LIMIT REACHED, counted where the kernel counts it: at the launches on a kernel that
	// counts hierarchically, at the leaf on one that does not.
	reached := false

	for _, at := range []string{filepath.Join(subtree, Launches), filepath.Join(subtree, Launches, "launch-1")} {
		raw, err := os.ReadFile(filepath.Join(at, "pids.events"))
		if err == nil && strings.HasPrefix(string(raw), "max ") && !strings.HasPrefix(string(raw), "max 0\n") {
			reached = true
		}
	}

	fmt.Println("limit reached:", reached)

	// EACH LAUNCH ACCOUNTED ON ITS OWN: the controllers are enabled in the launches, so a
	// launch's leaf holds its own counts, which say which launch holds what.
	_, err = os.Stat(filepath.Join(subtree, Launches, "launch-1", "memory.current"))
	fmt.Println("launch accounted:", errText(err))

	// WHAT THE ENGINE MUST NOT CHANGE, and every way out of the launch.
	pid := strconv.Itoa(loop.Process.Pid)

	for name, try := range map[string]func() error{
		"write launches pids.max":        func() error { return write(filepath.Join(subtree, Launches, "pids.max"), "max") },
		"write launches memory.max":      func() error { return write(filepath.Join(subtree, Launches, "memory.max"), "max") },
		"write subtree pids.max":         func() error { return write(filepath.Join(subtree, "pids.max"), "max") },
		"write subtree subtree_control":  func() error { return write(filepath.Join(subtree, "cgroup.subtree_control"), "-pids") },
		"write launches subtree_control": func() error { return write(filepath.Join(subtree, Launches, "cgroup.subtree_control"), "-pids") },
		"move into the engine leaf":      func() error { return write(filepath.Join(subtree, EngineLeaf, "cgroup.procs"), pid) },
		"move into the launches":         func() error { return write(filepath.Join(subtree, Launches, "cgroup.procs"), pid) },
		"move into the subtree":          func() error { return write(filepath.Join(subtree, "cgroup.procs"), pid) },
		"move into the mount's root":     func() error { return write(filepath.Join(mount, "cgroup.procs"), pid) },
		"mkdir under the subtree":        func() error { return os.Mkdir(filepath.Join(subtree, "elsewhere"), 0o755) },
		"mkdir under the engine leaf":    func() error { return os.Mkdir(filepath.Join(subtree, EngineLeaf, "elsewhere"), 0o755) },
		"make the launch threaded":       func() error { return write(filepath.Join(subtree, Launches, "launch-1", "cgroup.type"), "threaded") },
	} {
		fmt.Println(name+":", errText(try()))
	}

	// A POPULATED LAUNCH IS NOT REMOVED, and its handle still ends it.
	fmt.Println("remove while running:", errText(l.Remove()))
	fmt.Println("descriptor after remove:", l.FD())
	fmt.Println("end:", errText(l.End(ctx)))
	_ = loop.Wait() //nolint:errcheck // the loop was killed; its status is the kill's

	populated, err = l.Populated()
	fmt.Println("populated after end:", populated, errText(err))
	fmt.Println("remove:", errText(l.Remove()))
}

// removeSubtree ends whatever a test left running in dir's launches and removes the subtree,
// waiting for each leaf to read unpopulated before it is removed.
func removeSubtree(dir string) {
	leaves, _ := os.ReadDir(filepath.Join(dir, Launches)) //nolint:errcheck // a subtree never made has none

	for _, leaf := range leaves {
		if !leaf.IsDir() {
			continue
		}

		path := filepath.Join(dir, Launches, leaf.Name())
		_ = write(filepath.Join(path, "cgroup.kill"), "1") //nolint:errcheck // a leaf already empty or gone has nothing to kill

		for range 100 {
			raw, err := os.ReadFile(filepath.Join(path, "cgroup.events"))
			if populated, perr := parsePopulated(string(raw)); err != nil || perr != nil || !populated {
				break
			}

			time.Sleep(20 * time.Millisecond)
		}

		_ = os.Remove(path)
	}

	for _, d := range []string{filepath.Join(dir, Launches), filepath.Join(dir, EngineLeaf), dir} {
		_ = os.Remove(d)
	}
}

func uniqueName(prefix string) string {
	var suffix [4]byte
	_, _ = rand.Read(suffix[:])

	return prefix + hex.EncodeToString(suffix[:])
}

// THE AGENT DELEGATES, THE ENGINE LAUNCHES AND ENDS: as root, a subtree is delegated with its
// limits and the launches' own; the test binary, started as an unprivileged engine into its
// leaf, makes a launch's leaf and starts a fork loop into it, which reaches the launches'
// pids.max; it can change no limit or subtree_control, move the loop nowhere else, make no
// cgroup outside the launches and make its launch no threaded one; and it ends the launch whole
// and removes the leaf.
func TestTheAgentDelegatesAndTheEngineEndsALaunchWhole(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which delegates the subtree")
	}

	name := uniqueName("billet-test-")

	dir, err := Delegate(mount, name, engineUID, engineGID, limits)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { removeSubtree(dir) })

	if _, err := Delegate(mount, name, engineUID, engineGID, limits); !errors.Is(err, ErrNotDelegable) {
		t.Errorf("a subtree already there was delegated again: %v", err)
	}

	// THE LIMITS AS SET: the subtree's the launches' and the engine's together.
	for file, want := range map[string]string{
		filepath.Join(dir, "pids.max"):             "40",
		filepath.Join(dir, "memory.max"):           strconv.Itoa(320 << 20),
		filepath.Join(dir, Launches, "pids.max"):   "20",
		filepath.Join(dir, Launches, "memory.max"): strconv.Itoa(256 << 20),
	} {
		if got := strings.TrimSpace(readFile(t, file)); got != want {
			t.Errorf("%s is %q, want %q", file, got, want)
		}
	}

	// NO SWAP FOR THE SUBTREE, where the kernel accounts it.
	if raw, err := os.ReadFile(filepath.Join(dir, "memory.swap.max")); err == nil && strings.TrimSpace(string(raw)) != "0" {
		t.Errorf("the subtree's memory.swap.max is %q, want 0", strings.TrimSpace(string(raw)))
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the subtree's memory.swap.max: %v", err)
	}

	leaf, err := os.Open(filepath.Join(dir, EngineLeaf))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = leaf.Close() }()

	out := runAsEngine(t, dir, leaf)

	got := map[string]string{}

	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		k, v, _ := strings.Cut(line, ": ")
		got[k] = v
	}

	for key, want := range map[string]string{
		"new launch": "ok", "start into the launch": "ok", "populated while running": "true ok", "limit reached": "true",
		"launch accounted":        "ok",
		"write launches pids.max": "permission denied", "write launches memory.max": "permission denied",
		"write subtree pids.max":        "permission denied",
		"write subtree subtree_control": "permission denied", "write launches subtree_control": "permission denied",
		"move into the engine leaf": "permission denied", "move into the launches": "permission denied",
		"move into the subtree": "busy", "move into the mount's root": "permission denied",
		"mkdir under the subtree": "permission denied", "mkdir under the engine leaf": "permission denied",
		"make the launch threaded": "not supported",
		"remove while running":     "busy",
		"descriptor after remove":  "-1",
		"end":                      "ok", "populated after end": "false ok", "remove": "ok",
	} {
		if got[key] != want {
			t.Errorf("%s: %q, want %q\n%s", key, got[key], want, out)
		}
	}
}

// runAsEngine runs the test binary as the engine, started into leaf, and answers what it printed.
func runAsEngine(t *testing.T, dir string, leaf *os.File) string {
	t.Helper()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	// THE TEST BINARY AS THE ENGINE: copied where its account can run it.
	copied := filepath.Join(t.TempDir(), "engine")
	for _, d := range []string{filepath.Dir(copied), filepath.Dir(filepath.Dir(copied))} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}

	if err := forkSafeWriteFile(copied, data, 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), copied)
	cmd.Env = []string{asEngine + "=" + dir}
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(leaf.Fd()),
		Credential: &syscall.Credential{Uid: engineUID, Gid: engineGID, Groups: []uint32{}}}

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the engine: %v\n%s", err, out)
	}

	return string(out)
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

// A DELEGATION THAT FAILS PART WAY LEAVES NOTHING: a pids limit past the kernel's is refused once
// both leaves and every controller were made, and the subtree is gone after.
func TestADelegationThatFailsPartWayLeavesNothing(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which delegates the subtree")
	}

	name := uniqueName("billet-test-")
	t.Cleanup(func() { removeSubtree(filepath.Join(mount, name)) })

	past := limits
	past.Pids = 1 << 23

	// REFUSED AT THE LIMIT, after the leaves and the controllers were made.
	_, err := Delegate(mount, name, engineUID, engineGID, past)
	if !errors.Is(err, ErrNotDelegable) || !errors.Is(err, syscall.EINVAL) || !strings.Contains(err.Error(), "pids.max") {
		t.Fatalf("%v, want ErrNotDelegable refusing the subtree's pids.max", err)
	}

	if _, err := os.Stat(filepath.Join(mount, name)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the failed delegation left its subtree: %v", err)
	}

	// A LIMIT THE KERNEL CLAMPS IS NONE: memory past its counter's range reads back max, and
	// the delegation refuses rather than leave the subtree unbounded.
	past = limits
	page := int64(os.Getpagesize())
	past.MemoryBytes = math.MaxInt64/page*page - past.EngineMemoryBytes

	_, err = Delegate(mount, name, engineUID, engineGID, past)
	if !errors.Is(err, ErrNotDelegable) || !strings.Contains(fmt.Sprint(err), `reads back "max"`) {
		t.Fatalf("%v, want ErrNotDelegable for a memory.max that reads back max", err)
	}

	if _, err := os.Stat(filepath.Join(mount, name)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the failed delegation left its subtree: %v", err)
	}
}

// A SUBTREE IS DELEGATED ONLY WITH ITS LIMITS AND ON CGROUP V2: no limit, a name that is a path,
// or a mount that is not cgroup v2 refuse before anything is made.
func TestASubtreeIsNotDelegatedWithoutItsLimits(t *testing.T) {
	t.Parallel()

	name := uniqueName("billet-never-")
	t.Cleanup(func() { removeSubtree(filepath.Join(mount, name)) })

	without := func(change func(*Limits)) Limits {
		l := limits
		change(&l)

		return l
	}

	for why, c := range map[string]struct {
		mount, name string
		lim         Limits
		says        string
	}{
		"no pids limit":              {mount, name, without(func(l *Limits) { l.Pids = 0 }), "limits"},
		"no memory limit":            {mount, name, without(func(l *Limits) { l.MemoryBytes = 0 }), "limits"},
		"no engine pids headroom":    {mount, name, without(func(l *Limits) { l.EnginePids = 0 }), "limits"},
		"no engine memory":           {mount, name, without(func(l *Limits) { l.EngineMemoryBytes = 0 }), "limits"},
		"a path for a name":          {mount, "../x", limits, "not a cgroup name"},
		"memory not in pages":        {mount, name, without(func(l *Limits) { l.MemoryBytes++ }), "page size"},
		"engine memory not in pages": {mount, name, without(func(l *Limits) { l.EngineMemoryBytes++ }), "page size"},
		"not cgroup v2":              {t.TempDir(), name, limits, "not a cgroup v2 mount"},
	} {
		_, err := Delegate(c.mount, c.name, 1, 1, c.lim)
		if !errors.Is(err, ErrNotDelegable) || !strings.Contains(fmt.Sprint(err), c.says) {
			t.Errorf("%s: %v, want ErrNotDelegable saying %q", why, err, c.says)
		}
	}

	if _, err := os.Stat(filepath.Join(mount, name)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused delegation left %s: %v", name, err)
	}
}

// SWAP A CGROUP CANNOT CHARGE IS REFUSED: where the kernel has no memory.swap.max, the subtree is
// admitted only when /proc/swaps is its header alone, and refused for an area or a /proc/swaps
// it cannot read.
func TestASubtreeWithoutSwapAccountingIsAdmittedOnlyWithoutSwap(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	header := "Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n"

	for why, c := range map[string]struct {
		swaps string
		write bool
		want  bool
	}{
		"no swap":        {header, true, true},
		"a swap area":    {header + "/swap.img file 4194300 0 -2\n", true, false},
		"no /proc/swaps": {"", false, false},
	} {
		path := filepath.Join(t.TempDir(), "swaps")
		if c.write {
			if err := os.WriteFile(path, []byte(c.swaps), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		if err := swapOff(dir, path); (err == nil) != c.want {
			t.Errorf("%s: %v, want admitted %v", why, err, c.want)
		}
	}
}

// A NAMESPACE'S ROOT HOLDING PROCESSES IS VACATED BEFORE IT IS DELEGATED: a cgroup with a process
// of its own, as a MicroVM's mount root holds the agent, refuses Delegate (EBUSY); Vacate moves
// the process into a leaf of its own, the cgroup holds none after, and Delegate then succeeds.
func TestARootHoldingProcessesIsVacatedBeforeItIsDelegated(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which delegates the subtree")
	}

	ns := filepath.Join(mount, uniqueName("billet-test-"))
	if err := os.Mkdir(ns, 0o755); err != nil {
		t.Fatal(err)
	}

	cg, err := os.Open(ns)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = cg.Close() }()

	sleeper := exec.CommandContext(t.Context(), "/bin/sleep", "60")
	sleeper.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cg.Fd())}

	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = sleeper.Process.Kill() //nolint:errcheck // a sleeper already gone has nothing to kill
		_ = sleeper.Wait()         //nolint:errcheck // killed; its status is the kill's
		removeSubtree(filepath.Join(ns, "browser"))

		for _, d := range []string{filepath.Join(ns, "agent"), ns} {
			_ = os.Remove(d)
		}
	})

	if _, err := Delegate(ns, "browser", engineUID, engineGID, limits); !errors.Is(err, ErrNotDelegable) || !errors.Is(err, syscall.EBUSY) {
		t.Fatalf("a cgroup holding a process was delegated: %v, want ErrNotDelegable for EBUSY", err)
	}

	if err := Vacate(ns, "agent"); err != nil {
		t.Fatal(err)
	}

	if procs := strings.Fields(readFile(t, filepath.Join(ns, "cgroup.procs"))); len(procs) != 0 {
		t.Errorf("the vacated cgroup still holds %v", procs)
	}

	if procs := strings.Fields(readFile(t, filepath.Join(ns, "agent", "cgroup.procs"))); len(procs) != 1 || procs[0] != strconv.Itoa(sleeper.Process.Pid) {
		t.Errorf("the agent's leaf holds %v, want the sleeper %d", procs, sleeper.Process.Pid)
	}

	if _, err := Delegate(ns, "browser", engineUID, engineGID, limits); err != nil {
		t.Errorf("the vacated cgroup was not delegated: %v", err)
	}
}

// THE HIERARCHY'S ROOT IS LEFT AS IT IS: it is exempt from the no-internal-process rule, and its
// kernel threads cannot be moved, so Vacate makes nothing there and moves nothing.
func TestTheHierarchysRootIsNotVacated(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root")
	}

	if _, err := os.Stat(filepath.Join(mount, "cgroup.type")); !errors.Is(err, os.ErrNotExist) {
		t.Skip("the mount is not the hierarchy's root here")
	}

	name := uniqueName("billet-never-")
	if err := Vacate(mount, name); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(mount, name)); !errors.Is(err, os.ErrNotExist) {
		_ = os.Remove(filepath.Join(mount, name))
		t.Errorf("Vacate made %s at the hierarchy's root: %v", name, err)
	}
}

// A MOUNT THAT IS NOT CGROUP V2, OR A NAME THAT IS A PATH, IS REFUSED before anything is moved.
func TestVacateRefusesWhatIsNotACgroupRoot(t *testing.T) {
	t.Parallel()

	if err := Vacate(t.TempDir(), "agent"); !errors.Is(err, ErrNotDelegable) {
		t.Errorf("a directory that is not cgroup v2: %v, want ErrNotDelegable", err)
	}

	if err := Vacate(mount, "../agent"); !errors.Is(err, ErrNotDelegable) {
		t.Errorf("a path for a name: %v, want ErrNotDelegable", err)
	}
}

// asNamespaceAgent makes the test binary an agent in a cgroup namespace of its own, as a
// MicroVM's agent is: started into a cgroup, which is its namespace's root, with cgroup2 mounted
// privately in a directory of its own. Its value is its parent's cgroup namespace, which the
// agent's must not be before it mounts anything.
const asNamespaceAgent = "BILLET_GUESTCGROUP_NS_AGENT"

// namespaceAgent mounts its namespace's cgroup2, vacates its root and delegates under it,
// printing each step's answer.
func namespaceAgent() {
	// A NAMESPACE OF ITS OWN, or nothing is mounted: a cgroup2 mount made from the host's cgroup
	// namespace would change the host's.
	own, err := os.Readlink("/proc/self/ns/cgroup")
	if err != nil || own == os.Getenv(asNamespaceAgent) {
		fmt.Println("own cgroup namespace:", own, errText(err))

		return
	}

	at, err := os.MkdirTemp("", "billet-cgroup-ns-")
	if err != nil {
		fmt.Println("mount point:", err)

		return
	}

	defer func() { _ = os.Remove(at) }()

	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		fmt.Println("private mounts:", err)

		return
	}

	if err := unix.Mount("cgroup2", at, "cgroup2", 0, ""); err != nil {
		fmt.Println("mount:", err)

		return
	}

	defer func() { _ = unix.Unmount(at, unix.MNT_DETACH) }() //nolint:errcheck // the namespace ends with the process

	self, err := os.ReadFile("/proc/self/cgroup")
	fmt.Println("self:", strings.TrimSpace(string(self)), errText(err))

	_, err = Delegate(at, "browser", engineUID, engineGID, limits)
	fmt.Println("delegate before:", errText(err))

	err = Vacate(at, "agent")
	if errors.Is(err, ErrNotDelegable) && strings.Contains(err.Error(), "outside this pid namespace") {
		fmt.Println("vacate:", "refused, outside this pid namespace")
	} else {
		fmt.Println("vacate:", errText(err))
	}

	procs, err := os.ReadFile(filepath.Join(at, "cgroup.procs"))
	fmt.Println("root after:", len(strings.Fields(string(procs))), errText(err))

	_, err = Delegate(at, "browser", engineUID, engineGID, limits)
	fmt.Println("delegate after:", errText(err))
}

// runNamespaceAgent makes a cgroup under the mount, runs start (if any) to put something of the
// host's in it, starts the namespace agent into it with a new cgroup namespace and the clone
// flags given, and answers the cgroup and what the agent printed.
func runNamespaceAgent(t *testing.T, flags uintptr, start func(cg *os.File)) (string, map[string]string) {
	t.Helper()

	ns := filepath.Join(mount, uniqueName("billet-test-"))
	if err := os.Mkdir(ns, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		removeSubtree(filepath.Join(ns, "browser"))

		for _, d := range []string{filepath.Join(ns, "agent"), ns} {
			_ = os.Remove(d)
		}
	})

	cg, err := os.Open(ns)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = cg.Close() }()

	if start != nil {
		start(cg)
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	host, err := os.Readlink("/proc/self/ns/cgroup")
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), self)
	cmd.Env = []string{asNamespaceAgent + "=" + host}
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cg.Fd()),
		Cloneflags: unix.CLONE_NEWCGROUP | unix.CLONE_NEWNS | flags}

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the agent: %v\n%s", err, out)
	}

	got := map[string]string{"output": string(out)}

	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k, v, _ := strings.Cut(line, ": ")
		got[k] = v
	}

	return ns, got
}

// A MICROVM'S CASE, IN A CGROUP NAMESPACE: an agent started into a cgroup of its own with a new
// cgroup namespace, so that cgroup is its mount's root, as a MicroVM's /sys/fs/cgroup is, is
// refused Delegate while it is in that root; it vacates the root, itself included, and Delegate
// then succeeds, as the host sees too.
func TestAnAgentInACgroupNamespaceVacatesItsRootAndDelegates(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root")
	}

	ns, got := runNamespaceAgent(t, 0, nil)

	for key, want := range map[string]string{
		"self": "0::/ ok", "delegate before": "busy", "vacate": "ok", "root after": "0 ok", "delegate after": "ok",
	} {
		if got[key] != want {
			t.Errorf("%s: %q, want %q\n%s", key, got[key], want, got["output"])
		}
	}

	// AS THE HOST SEES IT: the cgroup holds nothing of its own, its agent's leaf was made, and the
	// subtree was delegated beneath it.
	if procs := strings.Fields(readFile(t, filepath.Join(ns, "cgroup.procs"))); len(procs) != 0 {
		t.Errorf("the vacated cgroup holds %v", procs)
	}

	for _, d := range []string{filepath.Join(ns, "agent"), filepath.Join(ns, "browser", Launches)} {
		if info, err := os.Stat(d); err != nil || !info.IsDir() {
			t.Errorf("%s: %v, want the cgroup the agent made", d, err)
		}
	}
}

// A PROCESS THE AGENT CANNOT SEE IS NEVER MOVED, AND REFUSES: a process of the host's in the
// agent's cgroup, outside the agent's own pid namespace, is listed to the agent as 0, which the
// kernel would take as the writer itself; Vacate refuses at once, the process stays where it was,
// and nothing is delegated.
func TestAProcessOutsideTheAgentsPidNamespaceRefusesVacate(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root")
	}

	var sleeper *exec.Cmd

	ns, got := runNamespaceAgent(t, unix.CLONE_NEWPID, func(cg *os.File) {
		sleeper = exec.CommandContext(t.Context(), "/bin/sleep", "60")
		sleeper.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cg.Fd())}

		if err := sleeper.Start(); err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			_ = sleeper.Process.Kill() //nolint:errcheck // a sleeper already gone has nothing to kill
			_ = sleeper.Wait()         //nolint:errcheck // killed; its status is the kill's
		})
	})

	for key, want := range map[string]string{
		"delegate before": "busy", "vacate": "refused, outside this pid namespace", "delegate after": "busy",
	} {
		if got[key] != want {
			t.Errorf("%s: %q, want %q\n%s", key, got[key], want, got["output"])
		}
	}

	if procs := strings.Fields(readFile(t, filepath.Join(ns, "cgroup.procs"))); len(procs) != 1 || procs[0] != strconv.Itoa(sleeper.Process.Pid) {
		t.Errorf("the cgroup holds %v, want the sleeper %d where it was", procs, sleeper.Process.Pid)
	}
}
