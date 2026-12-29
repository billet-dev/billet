package jailuid

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	deploymentA = "0123456789abcdef0123456789abcdef"
	deploymentB = "fedcba9876543210fedcba9876543210"
)

func registry(t *testing.T) Registry {
	t.Helper()

	return Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}
}

// base is a chroot base of the test's own, read as a node reads its own.
func base(t *testing.T) Base {
	t.Helper()

	b, err := BaseOf(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	return b
}

func neverHeld(Range) (bool, error) { return false, nil }

// A RANGE A DEPLOYMENT ON ANOTHER CHROOT BASE HOLDS IS REFUSED, BY NAME (#1336): its uid claims
// are apart from this one's, so the two could hand one uid to two microVMs. The refusal names
// whose range it meets and the command that clears one left behind, and nothing of its own is
// written. One that does not intersect registers beside it.
func TestARangeADeploymentOnAnotherBaseHoldsIsRefused(t *testing.T) {
	t.Parallel()

	g := registry(t)
	baseA, baseB := base(t), base(t)

	if err := g.Register(deploymentA, Range{Min: 900000, Count: 1024}, baseA, neverHeld); err != nil {
		t.Fatalf("the first deployment: %v", err)
	}

	for _, r := range []Range{
		{Min: 900000, Count: 1024},
		{Min: 901023, Count: 1},
		{Min: 899000, Count: 1001},
		{Min: 899000, Count: 4096},
	} {
		err := g.Register(deploymentB, r, baseB, neverHeld)

		var overlap *OverlapError
		if !errors.As(err, &overlap) || overlap.Other != deploymentA || overlap.Range != r {
			t.Fatalf("Register(%s) = %v, want refused for %s's range", r, err, deploymentA)
		}

		if !strings.Contains(err.Error(), "`billet node jail-uids forget "+deploymentA+"`") {
			t.Errorf("the refusal does not name the command that clears a range left behind: %v", err)
		}

		if err := g.Check(deploymentB, r, baseB); !errors.As(err, &overlap) {
			t.Errorf("Check(%s) = %v, want the same refusal", r, err)
		}
	}

	entries, err := g.Read()
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 1 {
		t.Fatalf("a refused registration wrote something: %+v", entries)
	}

	// THE EDGES: a range ending where the other begins, and one beginning where it ends.
	for _, r := range []Range{{Min: 898976, Count: 1024}, {Min: 901024, Count: 1024}} {
		if err := g.Register(deploymentB, r, baseB, neverHeld); err != nil {
			t.Fatalf("Register(%s) beside %s's 900000-901023: %v", r, deploymentA, err)
		}
	}
}

// DEPLOYMENTS ON ONE CHROOT BASE MAY SHARE A RANGE: their uid claims are one directory's, so no
// uid is claimed twice, which is every two default deployments on a host.
func TestDeploymentsOnOneBaseMayShareARange(t *testing.T) {
	t.Parallel()

	g := registry(t)
	shared := base(t)
	r := Range{Min: 900000, Count: 1024}

	if err := g.Register(deploymentA, r, shared, neverHeld); err != nil {
		t.Fatal(err)
	}

	if err := g.Register(deploymentB, r, shared, neverHeld); err != nil {
		t.Fatalf("a second deployment on the same base: %v", err)
	}

	if err := g.Check(deploymentB, r, shared); err != nil {
		t.Fatalf("Check on the same base: %v", err)
	}

	// A BASE NAMED THROUGH A LINK IS THE DIRECTORY IT NAMES, as the provider follows it: one
	// deployment's /srv/jailer and another's link to it share one claims directory.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(shared.Path, link); err != nil {
		t.Fatal(err)
	}

	viaLink, err := BaseOf(link)
	if err != nil {
		t.Fatalf("BaseOf a link to the base: %v", err)
	}

	if viaLink.Dev != shared.Dev || viaLink.Inode != shared.Inode || viaLink.Path != shared.Path {
		t.Fatalf("BaseOf(%s) = %+v, want the base it names, %+v", link, viaLink, shared)
	}

	if err := g.Check(deploymentB, r, viaLink); err != nil {
		t.Fatalf("Check on the same base through a link: %v", err)
	}
}

// A BASE IS JUDGED BY THE PATH ITS ENTRY RECORDED, READ AGAIN, never by the identity recorded
// alone: a base removed and made again (a new inode at its path) is still the base the other
// deployment claims under, and a recorded base whose path names nothing now, or another
// directory, is not the one being registered, which refuses where they intersect.
func TestABaseIsJudgedByItsPathReadAgain(t *testing.T) {
	t.Parallel()

	r := Range{Min: 900000, Count: 1024}

	t.Run("made again at its path", func(t *testing.T) {
		t.Parallel()

		g := registry(t)
		path := filepath.Join(t.TempDir(), "jailer")

		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}

		first, err := BaseOf(path)
		if err != nil {
			t.Fatal(err)
		}

		if err := g.Register(deploymentA, r, first, neverHeld); err != nil {
			t.Fatal(err)
		}

		// A PLACEHOLDER HOLDS THE OLD INODE, so the base made again takes a new one.
		keep := filepath.Join(filepath.Dir(path), "old")
		if err := os.Rename(path, keep); err != nil {
			t.Fatal(err)
		}

		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}

		again, err := BaseOf(path)
		if err != nil {
			t.Fatal(err)
		}

		if again.Inode == first.Inode {
			t.Fatal("the base made again kept its inode; the test proves nothing")
		}

		if err := g.Register(deploymentB, r, again, neverHeld); err != nil {
			t.Fatalf("a deployment on the base made again at the recorded path: %v", err)
		}
	})

	t.Run("its path gone", func(t *testing.T) {
		t.Parallel()

		g := registry(t)
		path := filepath.Join(t.TempDir(), "jailer")

		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}

		recorded, err := BaseOf(path)
		if err != nil {
			t.Fatal(err)
		}

		if err := g.Register(deploymentA, r, recorded, neverHeld); err != nil {
			t.Fatal(err)
		}

		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}

		// THE OLD IDENTITY, which another directory may take, judged no base at all.
		var overlap *OverlapError
		if err := g.Register(deploymentB, r, recorded, neverHeld); !errors.As(err, &overlap) {
			t.Fatalf("a range beside an entry whose base is gone = %v, want refused", err)
		}
	})
}

// A PROBE IS REFUSED BY ITS OWN DEPLOYMENT'S ENTRY ON ANOTHER BASE, where its node claims the same
// uids (a base changed in the configuration and the node not yet restarted), and a node's own
// registration on the new base is not: its start has proved the old base holds no jail of it.
func TestAProbeOnAnotherBaseThanItsNodesIsRefused(t *testing.T) {
	t.Parallel()

	g := registry(t)
	oldBase, newBase := base(t), base(t)
	r := Range{Min: 900000, Count: 1024}

	if err := g.Register(deploymentA, r, oldBase, neverHeld); err != nil {
		t.Fatal(err)
	}

	var overlap *OverlapError
	if err := g.Check(deploymentA, r, newBase); !errors.As(err, &overlap) || overlap.Other != deploymentA ||
		!strings.Contains(err.Error(), "restart its node") {
		t.Fatalf("a probe on another base than its node's = %v, want refused saying to restart the node", err)
	}

	if err := g.Check(deploymentA, r, oldBase); err != nil {
		t.Fatalf("a probe on its node's base: %v", err)
	}

	if err := g.Register(deploymentA, r, newBase, neverHeld); err != nil {
		t.Fatalf("a node's start on its new base: %v", err)
	}
}

// AN ENTRY THAT WOULD NOT READ BACK IS NEVER WRITTEN: every start and probe on the host refuses
// one it cannot read, until a reboot.
func TestAnEntryTooLongToReadBackIsNotWritten(t *testing.T) {
	t.Parallel()

	g := registry(t)
	long := Base{Path: "/" + strings.Repeat("j", maxEntry), Dev: 1, Inode: 2}

	if err := g.Register(deploymentA, Range{Min: 900000, Count: 64}, long, neverHeld); err == nil ||
		!strings.Contains(err.Error(), "past the") {
		t.Fatalf("Register with a base path past what a registry reads = %v, want refused", err)
	}

	if entries, err := g.Read(); err != nil || len(entries) != 0 {
		t.Fatalf("Read = %+v, %v, want nothing written", entries, err)
	}
}

// A DEPLOYMENT'S OWN EARLIER RANGE STAYS ITS OWN WHILE A UID CLAIM MAY HOLD IT: a node
// started with a new range keeps the old one registered while its microVMs may still run as
// its uids, or it cannot tell, and lets it go once none does.
func TestAnEarlierRangeStaysWhileItsUIDsMayBeHeld(t *testing.T) {
	t.Parallel()

	old, next := Range{Min: 900000, Count: 1024}, Range{Min: 910000, Count: 1024}

	for name, tc := range map[string]struct {
		held func(Range) (bool, error)
		kept bool
	}{
		"held":           {held: func(Range) (bool, error) { return true, nil }, kept: true},
		"could not tell": {held: func(Range) (bool, error) { return false, errors.New("unread") }, kept: true},
		"free":           {held: neverHeld},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			g := registry(t)
			baseA, baseB := base(t), base(t)

			if err := g.Register(deploymentA, old, baseA, neverHeld); err != nil {
				t.Fatal(err)
			}

			var asked []Range

			if err := g.Register(deploymentA, next, baseA, func(r Range) (bool, error) {
				asked = append(asked, r)

				return tc.held(r)
			}); err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(asked, []Range{old}) {
				t.Errorf("asked about %v, want only the earlier range", asked)
			}

			entries, err := g.Read()
			if err != nil {
				t.Fatal(err)
			}

			want := []Range{next}
			if tc.kept {
				want = append(want, old)
			}

			if len(entries) != 1 || !slices.Equal(entries[0].Ranges, want) {
				t.Fatalf("registered %+v, want %v", entries, want)
			}

			// AND A DEPLOYMENT ON ANOTHER BASE MEETS THE EARLIER RANGE ONLY WHILE IT IS KEPT.
			err = g.Register(deploymentB, old, baseB, neverHeld)
			if tc.kept != (err != nil) {
				t.Errorf("another deployment registering the earlier range = %v, want refused %v", err, tc.kept)
			}
		})
	}
}

// THE SAME DEPLOYMENT REGISTERING THE SAME RANGE AGAIN, as every start does, is not an
// intersection with itself and asks nothing about it.
func TestARestartRegistersItsOwnRangeAgain(t *testing.T) {
	t.Parallel()

	g := registry(t)
	b := base(t)
	r := Range{Min: 900000, Count: 1024}

	for range 2 {
		if err := g.Register(deploymentA, r, b, func(Range) (bool, error) {
			t.Error("asked whether the range being registered is held")

			return false, nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	entries, err := g.Read()
	if err != nil || len(entries) != 1 || !slices.Equal(entries[0].Ranges, []Range{r}) || entries[0].Schema != Schema {
		t.Fatalf("Read = %+v, %v", entries, err)
	}
}

// entryJSON is a registration as a file holds it, with extra appended inside the object.
func entryJSON(deployment, extra string) string {
	return fmt.Sprintf(`{"schema":1,"deployment":%q,"base":{"path":"/srv/jailer","dev":2049,"inode":131074},`+
		`"ranges":[{"min":900000,"count":1024}]%s}`, deployment, extra) + "\n"
}

// A REGISTRY NOT THERE HOLDS NONE; ANYTHING BILLET DID NOT WRITE IS COULD-NOT-TELL, never an
// empty registry, and refuses a registration rather than being written over. A later schema
// is read for what every schema keeps.
func TestARegistryItCannotReadWholeIsNeverEmpty(t *testing.T) {
	t.Parallel()

	g := registry(t)

	if entries, err := g.Read(); err != nil || entries != nil {
		t.Fatalf("Read of a registry not made = %v, %v, want none", entries, err)
	}

	valid := entryJSON(deploymentA, "")

	for name, tc := range map[string]struct {
		file, body string
		readable   bool
	}{
		"its own":                   {file: deploymentA, body: valid, readable: true},
		"a later schema's field":    {file: deploymentA, body: strings.Replace(entryJSON(deploymentA, `,"x":1`), `"schema":1`, `"schema":2`, 1), readable: true},
		"not a deployment's name":   {file: "stray", body: valid},
		"another deployment's body": {file: deploymentB, body: valid},
		"an unknown field":          {file: deploymentA, body: entryJSON(deploymentA, `,"x":1`)},
		"no schema":                 {file: deploymentA, body: strings.Replace(valid, `"schema":1,`, "", 1)},
		"no base":                   {file: deploymentA, body: strings.Replace(valid, `"inode":131074`, `"inode":0`, 1)},
		"no ranges":                 {file: deploymentA, body: strings.Replace(valid, `{"min":900000,"count":1024}`, "", 1)},
		"an empty range":            {file: deploymentA, body: strings.Replace(valid, `"count":1024`, `"count":0`, 1)},
		"a uid of root":             {file: deploymentA, body: strings.Replace(valid, `"min":900000`, `"min":0`, 1)},
		"two objects":               {file: deploymentA, body: valid + valid},
		"not JSON":                  {file: deploymentA, body: "900000 1024\n"},
		"a file truncated":          {file: deploymentA, body: valid[:20]},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			g := registry(t)

			if err := os.Mkdir(g.Dir, 0o700); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(g.Dir, tc.file), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}

			entries, err := g.Read()
			if tc.readable {
				if err != nil || len(entries) != 1 || entries[0].Base.Inode != 131074 {
					t.Fatalf("Read = %+v, %v, want the registration", entries, err)
				}

				return
			}

			if err == nil {
				t.Errorf("Read = %+v, want could-not-tell", entries)
			}

			if err := g.Register(deploymentB, Range{Min: 950000, Count: 64}, base(t), neverHeld); err == nil {
				t.Error("a registration beside an entry it could not read was written")
			}

			if err := g.Check(deploymentB, Range{Min: 950000, Count: 64}, base(t)); err == nil {
				t.Error("a check beside an entry it could not read passed")
			}
		})
	}
}

// A REGISTRY ANOTHER ACCOUNT COULD WRITE, OR A LINK IN ITS PLACE, IS REFUSED: what another
// account writes there would register ranges, or clear them.
func TestARegistryAnotherAccountCouldWriteIsRefused(t *testing.T) {
	t.Parallel()

	t.Run("writable by its group", func(t *testing.T) {
		t.Parallel()

		g := registry(t)

		if err := os.Mkdir(g.Dir, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.Chmod(g.Dir, 0o770); err != nil {
			t.Fatal(err)
		}

		if _, err := g.Read(); err == nil || !strings.Contains(err.Error(), "writable by another account") {
			t.Errorf("Read = %v, want refused", err)
		}

		if err := g.Register(deploymentA, Range{Min: 900000, Count: 64}, base(t), neverHeld); err == nil {
			t.Error("registered in a registry another account could write")
		}
	})

	t.Run("a link", func(t *testing.T) {
		t.Parallel()

		g := registry(t)
		target := t.TempDir()

		if err := os.Symlink(target, g.Dir); err != nil {
			t.Fatal(err)
		}

		if err := g.Register(deploymentA, Range{Min: 900000, Count: 64}, base(t), neverHeld); err == nil {
			t.Error("registered through a link")
		}

		names, err := os.ReadDir(target)
		if err != nil {
			t.Fatal(err)
		}

		if len(names) != 0 {
			t.Errorf("wrote %v through the link", names)
		}
	})
}

// FORGET ACTS ONLY ON PROOF: a registration is kept while its node holds its lifetime lock,
// whether or not anything runs as its uids, and while any range of it is in use or cannot be
// told, and removed once both are proved.
func TestForgetRemovesARegistrationOnlyOnProof(t *testing.T) {
	t.Parallel()

	g := registry(t)
	baseA, baseB := base(t), base(t)
	r := Range{Min: 900000, Count: 1024}
	unused := func(Range, Base) error { return nil }

	if err := g.Forget(deploymentA, unused); !errors.Is(err, ErrNotRegistered) {
		t.Fatalf("Forget of nothing = %v, want ErrNotRegistered", err)
	}

	if err := g.Register(deploymentA, r, baseA, neverHeld); err != nil {
		t.Fatal(err)
	}

	// A NODE BETWEEN JOBS: running, and nothing runs as its uids.
	release, err := g.Hold(deploymentA)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := g.Hold(deploymentA); err == nil {
		t.Error("a second hold of one deployment was granted")
	}

	if err := g.Forget(deploymentA, unused); !errors.Is(err, ErrRunning) {
		t.Fatalf("Forget while its node runs = %v, want ErrRunning", err)
	}

	release()

	inUse := errors.New("a process runs as uid 900003")

	if err := g.Forget(deploymentA, func(Range, Base) error { return inUse }); !errors.Is(err, inUse) {
		t.Fatalf("Forget with a uid in use = %v, want refused for it", err)
	}

	if err := g.Register(deploymentB, r, baseB, neverHeld); err == nil {
		t.Fatal("a range kept by a refused forget was given to another deployment")
	}

	var asked []Range

	var bases []Base

	if err := g.Forget(deploymentA, func(got Range, b Base) error {
		asked, bases = append(asked, got), append(bases, b)

		return nil
	}); err != nil {
		t.Fatalf("Forget on proof: %v", err)
	}

	// EACH RANGE PROVED ON THE BASE ITS ENTRY RECORDED, where its claims are.
	if !slices.Equal(asked, []Range{r}) || !slices.Equal(bases, []Base{baseA}) {
		t.Errorf("proved %v unused on %v, want %v on %v", asked, bases, []Range{r}, baseA)
	}

	if err := g.Register(deploymentB, r, baseB, neverHeld); err != nil {
		t.Fatalf("the forgotten range was not free: %v", err)
	}
}

// A LOCK HELD PAST ITS BOUND IS COULD-NOT-TELL: a registration never waits on a stopped
// holder for ever, and writes nothing.
func TestARegistrationWaitsForTheLockOnlyWithinItsBound(t *testing.T) {
	g := registry(t)

	if err := g.makeDir(); err != nil {
		t.Fatal(err)
	}

	unlock, err := g.lock()
	if err != nil {
		t.Fatal(err)
	}

	defer unlock()

	wait, poll := lockWait, lockPoll
	lockWait, lockPoll = 100*time.Millisecond, 10*time.Millisecond

	t.Cleanup(func() { lockWait, lockPoll = wait, poll })

	if err := g.Register(deploymentA, Range{Min: 900000, Count: 64}, base(t), neverHeld); err == nil ||
		!strings.Contains(err.Error(), "stayed locked") {
		t.Fatalf("Register under a held lock = %v, want refused", err)
	}

	if entries, err := g.Read(); err != nil || len(entries) != 0 {
		t.Fatalf("Read = %+v, %v, want nothing written", entries, err)
	}
}

// FREE IS THE LOWEST BLOCK FROM ITS START THAT NO OTHER BASE'S RANGE INTERSECTS, ending within its
// bound: a range on the same base shares, the next block is taken past one another holds, and
// nothing is answered where no block is left, the start is past the bound, or a block is empty.
func TestFreeIsTheLowestBlockNoOtherBaseHolds(t *testing.T) {
	t.Parallel()

	g := registry(t)
	mine, theirs := base(t), base(t)

	if err := g.Register(deploymentA, Range{Min: 1000, Count: 100}, theirs, neverHeld); err != nil {
		t.Fatal(err)
	}

	if err := g.Register(deploymentB, Range{Min: 1100, Count: 100}, mine, neverHeld); err != nil {
		t.Fatal(err)
	}

	entries, err := g.Read()
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		base                 Base
		count, from, highest int
		want                 int
		free                 bool
	}{
		"past another base's":    {base: mine, count: 100, from: 1000, highest: 2000, want: 1100, free: true},
		"no base shares nothing": {base: Base{}, count: 100, from: 1000, highest: 2000, want: 1200, free: true},
		"the first block free":   {base: mine, count: 100, from: 1200, highest: 2000, want: 1200, free: true},
		"no block left":          {base: Base{}, count: 100, from: 1000, highest: 1199},
		"the last block exactly": {base: Base{}, count: 100, from: 1000, highest: 1299, want: 1200, free: true},
		"a start past the bound": {base: mine, count: 100, from: 3000, highest: 2000},
		"an empty block":         {base: mine, count: 0, from: 1000, highest: 2000},
	} {
		got, ok := Free(entries, tc.base, tc.count, tc.from, tc.highest)
		if ok != tc.free || (ok && got != tc.want) {
			t.Errorf("%s: Free = %d, %v, want %d, %v", name, got, ok, tc.want, tc.free)
		}
	}
}

// CHECKSTART PASSES OVER THE DEPLOYMENT'S OWN ENTRY, AS ITS START DOES, WHERE CHECK DOES NOT: its node
// claimed under the old base, and a probe there would share its uids, while its start on the new
// base proved the old one holds no jail of it.
func TestCheckStartPassesOverItsOwnEntry(t *testing.T) {
	t.Parallel()

	g := registry(t)
	oldBase, newBase := base(t), base(t)
	r := Range{Min: 900000, Count: 1024}

	if err := g.Register(deploymentA, r, oldBase, neverHeld); err != nil {
		t.Fatal(err)
	}

	entries, err := g.CheckStart(deploymentA, r, newBase)
	if err != nil || len(entries) != 1 {
		t.Fatalf("CheckStart beside its own entry on another base = %+v, %v, want passed", entries, err)
	}

	if _, err := g.CheckStart(deploymentB, r, newBase); err == nil {
		t.Fatal("CheckStart passed over another deployment's entry")
	}

	if err := g.Check(deploymentA, r, newBase); err == nil {
		t.Fatal("Check passed over its own entry on another base")
	}
}

// A LOCK LET GO IS FREE AT ONCE, though a process started meanwhile still holds a copy of its descriptor, as each does from
// its fork to its exec: a node that had just stopped would otherwise be told of as running.
func TestALockLetGoIsFreeThoughAChildHoldsItsDescriptor(t *testing.T) {
	t.Parallel()

	g := registry(t)
	if err := g.makeDir(); err != nil {
		t.Fatal(err)
	}

	f, err := g.openLock(deploymentA + heldSuffix)
	if err != nil {
		t.Fatal(err)
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	inherited, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := syscall.Close(inherited); err != nil {
			t.Error(err)
		}
	})

	letGo(f)

	release, err := g.Hold(deploymentA)
	if err != nil {
		t.Fatalf("Hold once it was let go: %v", err)
	}

	release()
}

// EVERY LOCK OF THE REGISTRY'S IS LET GO SO, beside processes that start all the while.
func TestTheRegistrysLocksAreFreeBesideStartingProcesses(t *testing.T) {
	t.Parallel()

	g := registry(t)

	var starts sync.WaitGroup

	stop := make(chan struct{})

	for range 4 {
		starts.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}

				if err := exec.CommandContext(t.Context(), "true").Run(); err != nil {
					t.Errorf("start a process: %v", err)

					return
				}
			}
		})
	}

	defer starts.Wait()
	defer close(stop)

	for i := range 300 {
		release, err := g.Hold(deploymentA)
		if err != nil {
			t.Fatalf("hold %d, after the last was let go: %v", i, err)
		}

		release()
	}
}
