package jailuid

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

	// ONE BASE BY ITS DEVICE AND INODE, never by its path: a link to it is the same base.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(shared.Path, link); err != nil {
		t.Fatal(err)
	}

	viaLink := Base{Path: link, Dev: shared.Dev, Inode: shared.Inode}
	if err := g.Check(deploymentB, r, viaLink); err != nil {
		t.Fatalf("Check on the same base by another path: %v", err)
	}

	if _, err := BaseOf(link); err == nil {
		t.Error("BaseOf followed a link at the base")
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
	unused := func(Range) error { return nil }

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

	if err := g.Forget(deploymentA, func(Range) error { return inUse }); !errors.Is(err, inUse) {
		t.Fatalf("Forget with a uid in use = %v, want refused for it", err)
	}

	if err := g.Register(deploymentB, r, baseB, neverHeld); err == nil {
		t.Fatal("a range kept by a refused forget was given to another deployment")
	}

	var asked []Range

	if err := g.Forget(deploymentA, func(got Range) error {
		asked = append(asked, got)

		return nil
	}); err != nil {
		t.Fatalf("Forget on proof: %v", err)
	}

	if !slices.Equal(asked, []Range{r}) {
		t.Errorf("proved %v unused, want %v", asked, []Range{r})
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
