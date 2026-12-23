//go:build linux

package guestcheckout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCgroups is a cgroup2 tree of plain directories under a temporary root, whose kernel
// is the test's: a cgroup reads frozen exactly while its cgroup.freeze holds "1", and is
// populated unless the test says it is empty.
type fakeCgroups struct {
	root string

	mu    sync.Mutex
	empty map[string]bool
	// stuck cgroups never read frozen, whatever is written to them.
	stuck map[string]bool
}

func newFakeCgroups(t *testing.T, groups ...string) *fakeCgroups {
	t.Helper()

	c := &fakeCgroups{root: t.TempDir(), empty: map[string]bool{}, stuck: map[string]bool{}}

	writeCgroupFile(t, c.root, "", "cgroup.procs", "")

	for _, g := range groups {
		c.add(t, g)
	}

	return c
}

// add makes g and every slice above it, each with an empty process list and a freezer
// reading "0".
func (c *fakeCgroups) add(t *testing.T, g string) {
	t.Helper()

	parts := strings.Split(g, "/")
	for i := range parts {
		p := strings.Join(parts[:i+1], "/")
		if _, err := os.Stat(filepath.Join(c.root, p)); err == nil {
			continue
		}

		if err := os.MkdirAll(filepath.Join(c.root, p), 0o755); err != nil {
			t.Fatal(err)
		}

		writeCgroupFile(t, c.root, p, "cgroup.freeze", "0\n")
		writeCgroupFile(t, c.root, p, "cgroup.procs", "")
	}
}

// replace puts a new cgroup at g in place of the one there: made beside it and renamed over
// it once it is removed, so it is another inode, as a unit started again under the same name
// is (kernfs numbers each with a generation of its own; a plain filesystem may give a removed
// directory's number to the next it makes).
func (c *fakeCgroups) replace(t *testing.T, g string) {
	t.Helper()

	staged := g + ".new"
	c.add(t, staged)

	if err := os.RemoveAll(filepath.Join(c.root, g)); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(filepath.Join(c.root, staged), filepath.Join(c.root, g)); err != nil {
		t.Fatal(err)
	}
}

func (c *fakeCgroups) events(fd int) ([]byte, error) {
	raw, err := readAt(fd, "cgroup.freeze")
	if err != nil {
		return nil, err
	}

	dir, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil {
		return nil, err
	}

	rel, err := filepath.Rel(c.root, dir)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	populated := "1"
	if c.empty[rel] {
		populated = "0"
	}

	frozen := "0"
	if strings.TrimSpace(string(raw)) == "1" && !c.stuck[rel] {
		frozen = "1"
	}

	return []byte("populated " + populated + "\nfrozen " + frozen + "\n"), nil
}

func (c *fakeCgroups) freezer(kept []string) *CgroupFreezer {
	return &CgroupFreezer{Root: c.root, Kept: kept, events: c.events,
		kernelThread: func(pid int) (bool, error) { return pid < 100, nil }, helperWait: 200 * time.Millisecond}
}

func (c *fakeCgroups) freezeOf(t *testing.T, g string) string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(c.root, g, "cgroup.freeze"))
	if err != nil {
		t.Fatal(err)
	}

	return strings.TrimSpace(string(raw))
}

func writeCgroupFile(t *testing.T, root, group, file, body string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(root, group, file), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// guestKept is a guest's kept list in a test, with init and two of the system's own.
var guestKept = []string{"init.scope", "system.slice/systemd-journald.service",
	"system.slice/billet-guest-checkout.service", "system.slice/billet-guest-secrets.service"}

// A SUSPENSION FREEZES EVERY CGROUP BUT WHAT IT KEEPS (#514): the users' slice whole, and each
// of the system's units but the system's own and the two the barrier runs through, owning each
// before it is frozen; a cgroup frozen by something else is never owned; and a thaw lets go
// of what it owns alone, which leaves the other frozen.
func TestAFreezeHoldsAllButWhatItKeepsAndOwnsEachFirst(t *testing.T) {
	t.Parallel()

	frozen := []string{"user.slice", "system.slice/postgresql.service", "system.slice/docker-abc.scope",
		"system.slice/system-getty.slice", "system.slice/billet-guest-attach-workspace.service",
		"system.slice/billet-guest-coding-agent.service", "system.slice/billet-agent.service"}
	paused := "system.slice/paused-by-its-owner.service"

	c := newFakeCgroups(t, append(append(slices.Clone(frozen), guestKept...), paused)...)
	writeCgroupFile(t, c.root, paused, "cgroup.freeze", "1\n")

	f := c.freezer(guestKept)

	var owned []Cgroup

	err := f.Freeze(bounded(t), nil, func(cg Cgroup) error {
		// OWNED BEFORE IT IS WRITTEN.
		if got := c.freezeOf(t, cg.Path); got != "0" {
			t.Errorf("%s was frozen before it was owned (%s)", cg.Path, got)
		}

		owned = append(owned, cg)

		return nil
	})
	if err != nil {
		t.Fatalf("Freeze: %v", err)
	}

	paths := make([]string, 0, len(owned))
	for _, cg := range owned {
		paths = append(paths, cg.Path)

		if cg.Inode == 0 {
			t.Errorf("%s was owned by no inode", cg.Path)
		}
	}

	slices.Sort(paths)
	slices.Sort(frozen)

	if !slices.Equal(paths, frozen) {
		t.Errorf("a freeze owned %v, want %v", paths, frozen)
	}

	for _, g := range guestKept {
		if got := c.freezeOf(t, g); got != "0" {
			t.Errorf("%s, which is kept, reads %s", g, got)
		}
	}

	for _, cg := range owned {
		if err := f.Thaw(t.Context(), cg); err != nil {
			t.Fatalf("Thaw %s: %v", cg.Path, err)
		}

		if got := c.freezeOf(t, cg.Path); got != "0" {
			t.Errorf("%s reads %s after its thaw", cg.Path, got)
		}
	}

	if got := c.freezeOf(t, paused); got != "1" {
		t.Errorf("a cgroup frozen by something else reads %s after the thaw, want still 1", got)
	}
}

// A THAW NEVER RELEASES A CGROUP THAT REPLACED ONE IT FROZE: a unit started again under the
// same name is another directory, which is not the barrier's to let go of.
func TestAThawLeavesACgroupThatReplacedItsOwn(t *testing.T) {
	t.Parallel()

	c := newFakeCgroups(t, append([]string{"system.slice/postgresql.service"}, guestKept...)...)
	f := c.freezer(guestKept)

	var owned []Cgroup
	if err := f.Freeze(bounded(t), nil, func(cg Cgroup) error { owned = append(owned, cg); return nil }); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(c.root, "system.slice", "postgresql.service")
	c.replace(t, "system.slice/postgresql.service")
	writeCgroupFile(t, c.root, "system.slice/postgresql.service", "cgroup.freeze", "1\n")

	if err := f.Thaw(t.Context(), owned[0]); err != nil {
		t.Fatalf("Thaw: %v", err)
	}

	if got := c.freezeOf(t, "system.slice/postgresql.service"); got != "1" {
		t.Errorf("a cgroup that replaced the one frozen reads %s after a thaw, want left as it was", got)
	}

	// AND ONE GONE IS NOTHING TO LET GO OF.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}

	if err := f.Thaw(t.Context(), owned[0]); err != nil {
		t.Errorf("a thaw of a cgroup gone answered %v", err)
	}
}

// A FREEZE LISTS AGAIN UNTIL A PASS FINDS NOTHING NEW: a unit started while it froze is
// frozen too.
func TestAFreezeFreezesWhatStartedWhileItFroze(t *testing.T) {
	t.Parallel()

	c := newFakeCgroups(t, append([]string{"user.slice"}, guestKept...)...)
	f := c.freezer(guestKept)

	started := false

	var owned []string

	err := f.Freeze(bounded(t), nil, func(cg Cgroup) error {
		owned = append(owned, cg.Path)

		if !started {
			started = true

			c.add(t, "system.slice/run-u7.service")
		}

		return nil
	})
	if err != nil {
		t.Fatalf("Freeze: %v", err)
	}

	if !slices.Contains(owned, "system.slice/run-u7.service") || c.freezeOf(t, "system.slice/run-u7.service") != "1" {
		t.Errorf("a unit started during the freeze was not frozen (owned %v)", owned)
	}
}

// A FREEZE IS ANSWERED ONLY ONCE EVERYTHING OUTSIDE WHAT IT KEEPS IS PROVED HELD: a cgroup
// that never reads frozen fails it within its bound, and so does a process directly in a
// slice it descended into or a process in the root that is not a kernel thread, which no
// freezer holds; what it owned is still named, for a thaw.
func TestAFreezeRefusesWhatItCannotProveHeld(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, c *fakeCgroups)
		want  string
	}{
		{"a cgroup that never reads frozen", func(t *testing.T, c *fakeCgroups) {
			t.Helper()

			c.stuck["user.slice"] = true
		}, "did not read frozen 1"},
		{"a process directly in a slice it descended into", func(t *testing.T, c *fakeCgroups) {
			t.Helper()

			writeCgroupFile(t, c.root, "system.slice", "cgroup.procs", "4242\n")
		}, "runs directly in"},
		{"a process in the root that is not a kernel thread", func(t *testing.T, c *fakeCgroups) {
			t.Helper()

			writeCgroupFile(t, c.root, "", "cgroup.procs", "2\n4242\n")
		}, "runs directly in"},
		// AN EMPTY CGROUP READS FROZEN AT ONCE ONCE FROZEN: one that does not, whoever asked its
		// freeze, is one a process is about to run in.
		{"an empty cgroup that does not read frozen", func(t *testing.T, c *fakeCgroups) {
			t.Helper()

			c.add(t, "machine.slice")
			writeCgroupFile(t, c.root, "machine.slice", "cgroup.freeze", "1\n")
			c.empty["machine.slice"], c.stuck["machine.slice"] = true, true
		}, "neither kept nor frozen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c := newFakeCgroups(t, append([]string{"user.slice", "system.slice/postgresql.service"}, guestKept...)...)
			tc.setup(t, c)

			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()

			var owned int

			err := c.freezer(guestKept).Freeze(ctx, nil, func(Cgroup) error { owned++; return nil })
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Freeze = %v, want it refused for %q", err, tc.want)
			}

			if owned != 2 {
				t.Errorf("a refused freeze named %d cgroups it froze, want 2", owned)
			}
		})
	}

	// KERNEL THREADS ALONE IN THE ROOT ARE NO REFUSAL.
	c := newFakeCgroups(t, append([]string{"user.slice"}, guestKept...)...)
	writeCgroupFile(t, c.root, "", "cgroup.procs", "2\n3\n")

	if err := c.freezer(guestKept).Freeze(bounded(t), nil, func(Cgroup) error { return nil }); err != nil {
		t.Errorf("a root holding kernel threads alone refused the freeze: %v", err)
	}

	// AN OWNER WHO CANNOT RECORD A CGROUP FREEZES NOTHING MORE.
	c2 := newFakeCgroups(t, append([]string{"user.slice"}, guestKept...)...)
	refused := errors.New("the journal's disk is full")

	if err := c2.freezer(guestKept).Freeze(bounded(t), nil, func(Cgroup) error { return refused }); !errors.Is(err,
		refused) {
		t.Errorf("a freeze whose owner refused answered %v", err)
	}

	if got := c2.freezeOf(t, "user.slice"); got != "0" {
		t.Errorf("a cgroup its owner could not record was frozen (%s)", got)
	}
}

// THE KEPT LIST NAMES THE BARRIER'S TWO SERVICES, THE HOME'S FLUSHER AND INIT, and nothing of the owner's.
func TestTheKeptListIsTheSystemsAndTheBarriers(t *testing.T) {
	t.Parallel()

	for _, want := range []string{"init.scope", "system.slice/billet-guest-checkout.service",
		"system.slice/billet-guest-secrets.service", "system.slice/billet-guest-home-flush.service",
		"system.slice/systemd-journald.service"} {
		if !slices.Contains(KeptCgroups, want) {
			t.Errorf("KeptCgroups leaves out %s", want)
		}
	}

	for _, k := range KeptCgroups {
		if !cgroupPath(k) || strings.Contains(k, "coding-agent") || strings.Contains(k, "attach") ||
			strings.HasPrefix(k, "user.slice") || strings.Contains(k, "docker") {
			t.Errorf("KeptCgroups keeps %s running, which the barrier must freeze", k)
		}
	}
}

// AN OWNED CGROUP IS FROZEN AGAIN: a service that recorded a cgroup and stopped before its
// write finishes the freeze when it is asked again, and a unit that replaced the one it owned
// under the same name is a new target of its own, never the owned one.
func TestAnOwnedCgroupIsFrozenAgainAndAReplacementIsANewTarget(t *testing.T) {
	t.Parallel()

	c := newFakeCgroups(t, append([]string{"system.slice/postgresql.service", "user.slice"}, guestKept...)...)
	f := c.freezer(guestKept)

	d, err := f.openCgroup("system.slice/postgresql.service")
	if err != nil {
		t.Fatal(err)
	}

	recorded := Cgroup{Path: "system.slice/postgresql.service", Inode: d.inode}
	d.close()

	var owned []string

	if err := f.Freeze(bounded(t), []Cgroup{recorded}, func(cg Cgroup) error {
		owned = append(owned, cg.Path)

		return nil
	}); err != nil {
		t.Fatalf("Freeze: %v", err)
	}

	if got := c.freezeOf(t, recorded.Path); got != "1" {
		t.Errorf("a cgroup recorded and never written reads %s after the freeze asked again", got)
	}

	if slices.Contains(owned, recorded.Path) {
		t.Errorf("a cgroup already owned was owned again: %v", owned)
	}

	// A REPLACEMENT UNDER THE SAME NAME IS A TARGET OF ITS OWN.
	c.replace(t, recorded.Path)

	owned = nil

	if err := f.Freeze(bounded(t), []Cgroup{recorded}, func(cg Cgroup) error {
		owned = append(owned, cg.Path)

		return nil
	}); err != nil {
		t.Fatalf("Freeze: %v", err)
	}

	if !slices.Contains(owned, recorded.Path) || c.freezeOf(t, recorded.Path) != "1" {
		t.Errorf("a replacement under an owned name was not owned and frozen (owned %v)", owned)
	}
}

// A KEPT CGROUP RUNS, ITS CHILDREN DO NOT: anything a kept unit delegated is frozen.
func TestAKeptCgroupsChildrenAreFrozen(t *testing.T) {
	t.Parallel()

	child := "system.slice/billet-guest-checkout.service/worker"
	c := newFakeCgroups(t, append([]string{child}, guestKept...)...)

	var owned []string

	if err := c.freezer(guestKept).Freeze(bounded(t), nil, func(cg Cgroup) error {
		owned = append(owned, cg.Path)

		return nil
	}); err != nil {
		t.Fatalf("Freeze: %v", err)
	}

	if !slices.Contains(owned, child) || c.freezeOf(t, child) != "1" {
		t.Errorf("a kept unit's child was left running (owned %v)", owned)
	}

	if c.freezeOf(t, "system.slice/billet-guest-checkout.service") != "0" {
		t.Error("the kept unit itself was frozen")
	}
}

// A USERMODE HELPER IN THE ROOT IS WAITED OUT: one that ends within its wait refuses nothing.
func TestAHelperInTheRootIsWaitedOut(t *testing.T) {
	t.Parallel()

	c := newFakeCgroups(t, append([]string{"user.slice"}, guestKept...)...)
	writeCgroupFile(t, c.root, "", "cgroup.procs", "2\n4242\n")

	// THE HELPER ENDS THE FIRST TIME THE FREEZE ASKS ABOUT IT: no clock decides the test, and
	// the wait is long enough only to stop a freeze that would never return.
	f := c.freezer(guestKept)
	f.helperWait = 5 * time.Second

	var once sync.Once

	f.kernelThread = func(pid int) (bool, error) {
		if pid == 4242 {
			once.Do(func() {
				if err := os.WriteFile(filepath.Join(c.root, "cgroup.procs"), []byte("2\n"), 0o644); err != nil {
					t.Error(err)
				}
			})
		}

		return pid < 100, nil
	}

	if err := f.Freeze(bounded(t), nil, func(Cgroup) error { return nil }); err != nil {
		t.Errorf("a helper that ended within its wait refused the freeze: %v", err)
	}
}

// bounded is the test's context with a bound that only a freeze that never returns reaches.
func bounded(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)

	return ctx
}

// A THAW ITS ASKER GAVE UP ON WRITES NOTHING: the cgroup stays frozen, and owned, for the way
// back asked again.
func TestAThawGivenUpWritesNothing(t *testing.T) {
	t.Parallel()

	c := newFakeCgroups(t, append([]string{"user.slice"}, guestKept...)...)
	f := c.freezer(guestKept)

	var owned []Cgroup

	if err := f.Freeze(bounded(t), nil, func(cg Cgroup) error {
		owned = append(owned, cg)

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := f.Thaw(ctx, owned[0]); err == nil {
		t.Error("a thaw given up was answered done")
	}

	if got := c.freezeOf(t, owned[0].Path); got != "1" {
		t.Errorf("a thaw given up wrote %s", got)
	}
}

// A FREEZE GIVEN UP BEFORE IT BEGAN OWNS AND WRITES NOTHING.
func TestAFreezeGivenUpOwnsNothing(t *testing.T) {
	t.Parallel()

	c := newFakeCgroups(t, append([]string{"user.slice"}, guestKept...)...)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	owned := 0

	if err := c.freezer(guestKept).Freeze(ctx, nil, func(Cgroup) error {
		owned++

		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Errorf("a freeze given up = %v", err)
	}

	if owned != 0 || c.freezeOf(t, "user.slice") != "0" {
		t.Errorf("a freeze given up owned %d cgroups, user.slice's freeze reads %s", owned, c.freezeOf(t, "user.slice"))
	}
}
