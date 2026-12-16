package jailuid

import (
	"errors"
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

func neverHeld(Range) (bool, error) { return false, nil }

// A RANGE ANOTHER DEPLOYMENT HOLDS IS REFUSED, BY NAME (#1336): the second deployment to
// start on a host with an intersecting range is told whose range it meets and how to clear
// it, and nothing of its own is written. One that does not intersect registers beside it.
func TestARangeAnotherDeploymentHoldsIsRefused(t *testing.T) {
	t.Parallel()

	g := registry(t)

	if err := g.Register(deploymentA, Range{Min: 900000, Count: 1024}, neverHeld); err != nil {
		t.Fatalf("the first deployment: %v", err)
	}

	for _, r := range []Range{
		{Min: 900000, Count: 1024},
		{Min: 901023, Count: 1},
		{Min: 899000, Count: 1001},
		{Min: 899000, Count: 4096},
	} {
		err := g.Register(deploymentB, r, neverHeld)

		var overlap *OverlapError
		if !errors.As(err, &overlap) || overlap.Other != deploymentA || overlap.Range != r {
			t.Fatalf("Register(%s) = %v, want refused for %s's range", r, err, deploymentA)
		}

		if !strings.Contains(err.Error(), "billet node forget-jail-uids "+deploymentA) {
			t.Errorf("the refusal does not say how to clear a range left behind: %v", err)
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
		if err := g.Register(deploymentB, r, neverHeld); err != nil {
			t.Fatalf("Register(%s) beside %s's 900000-901023: %v", r, deploymentA, err)
		}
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

			if err := g.Register(deploymentA, old, neverHeld); err != nil {
				t.Fatal(err)
			}

			var asked []Range

			if err := g.Register(deploymentA, next, func(r Range) (bool, error) {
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

			// AND ANOTHER DEPLOYMENT MEETS THE EARLIER RANGE ONLY WHILE IT IS KEPT.
			err = g.Register(deploymentB, old, neverHeld)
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
	r := Range{Min: 900000, Count: 1024}

	for range 2 {
		if err := g.Register(deploymentA, r, func(Range) (bool, error) {
			t.Error("asked whether the range being registered is held")

			return false, nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	entries, err := g.Read()
	if err != nil || len(entries) != 1 || !slices.Equal(entries[0].Ranges, []Range{r}) {
		t.Fatalf("Read = %+v, %v", entries, err)
	}
}

// A REGISTRY NOT THERE HOLDS NONE; ANYTHING BILLET DID NOT WRITE IS COULD-NOT-TELL, never an
// empty registry, and refuses a registration rather than being written over.
func TestARegistryItCannotReadWholeIsNeverEmpty(t *testing.T) {
	t.Parallel()

	g := registry(t)

	if entries, err := g.Read(); err != nil || entries != nil {
		t.Fatalf("Read of a registry not made = %v, %v, want none", entries, err)
	}

	valid := `{"deployment":"` + deploymentA + `","ranges":[{"min":900000,"count":1024}]}` + "\n"

	for name, tc := range map[string]struct{ file, body string }{
		"not a deployment's name":   {file: "stray", body: valid},
		"another deployment's body": {file: deploymentB, body: valid},
		"an unknown field": {file: deploymentA,
			body: `{"deployment":"` + deploymentA + `","ranges":[{"min":900000,"count":1024}],"x":1}`},
		"no ranges":        {file: deploymentA, body: `{"deployment":"` + deploymentA + `","ranges":[]}`},
		"an empty range":   {file: deploymentA, body: `{"deployment":"` + deploymentA + `","ranges":[{"min":900000,"count":0}]}`},
		"a uid of root":    {file: deploymentA, body: `{"deployment":"` + deploymentA + `","ranges":[{"min":0,"count":10}]}`},
		"two objects":      {file: deploymentA, body: valid + valid},
		"not JSON":         {file: deploymentA, body: "900000 1024\n"},
		"a file truncated": {file: deploymentA, body: valid[:20]},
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

			if entries, err := g.Read(); err == nil {
				t.Errorf("Read = %+v, want could-not-tell", entries)
			}

			if err := g.Register(deploymentB, Range{Min: 950000, Count: 64}, neverHeld); err == nil {
				t.Error("a registration beside an entry it could not read was written")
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

		if err := g.Register(deploymentA, Range{Min: 900000, Count: 64}, neverHeld); err == nil {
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

		if err := g.Register(deploymentA, Range{Min: 900000, Count: 64}, neverHeld); err == nil {
			t.Error("registered through a link")
		}

		if names, _ := os.ReadDir(target); len(names) != 0 {
			t.Errorf("wrote %v through the link", names)
		}
	})
}

// FORGET ACTS ONLY ON PROOF: a registration is removed once every range of it is proved
// unused, and kept, said, when any is not or cannot be told.
func TestForgetRemovesARegistrationOnlyOnProof(t *testing.T) {
	t.Parallel()

	g := registry(t)
	r := Range{Min: 900000, Count: 1024}

	if err := g.Forget(deploymentA, func(Range) error { return nil }); !errors.Is(err, ErrNotRegistered) {
		t.Fatalf("Forget of nothing = %v, want ErrNotRegistered", err)
	}

	if err := g.Register(deploymentA, r, neverHeld); err != nil {
		t.Fatal(err)
	}

	inUse := errors.New("a process runs as uid 900003")

	if err := g.Forget(deploymentA, func(Range) error { return inUse }); !errors.Is(err, inUse) {
		t.Fatalf("Forget with a uid in use = %v, want refused for it", err)
	}

	if err := g.Register(deploymentB, r, neverHeld); err == nil {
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

	if err := g.Register(deploymentB, r, neverHeld); err != nil {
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

	if err := g.Register(deploymentA, Range{Min: 900000, Count: 64}, neverHeld); err == nil ||
		!strings.Contains(err.Error(), "stayed locked") {
		t.Fatalf("Register under a held lock = %v, want refused", err)
	}

	if entries, err := g.Read(); err != nil || len(entries) != 0 {
		t.Fatalf("Read = %+v, %v, want nothing written", entries, err)
	}
}
