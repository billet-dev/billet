package alloc

import (
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// WHAT COVERS A SCALE SET'S KEPT ASSIGNMENTS IS ITS OWN RUNNERS, WHATEVER TIER HOLDS THEM (#1198). A
// lease whose runner the plane registered to another set, or to the same id under another owner,
// covers none of them and counts in none of the three sums, and one another tier holds since a swap
// covers them (its start is recorded under its own tier and its completion handed to it, #2376); one
// whose set is not recorded is counted as its own tier's set's, as every lease was
// before, unless its owner is recorded and is another's (#2666), and so is every lease of the tier when the reader names no set. A lease with no
// pool record still counts as a runner, never as claimed.
func TestAKeptAssignmentIsCoveredOnlyByItsOwnScaleSetsRunners(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		tier   string
		set    int64
		owner  string
		noPool bool
		read   KeptSet
		want   KeptCover
	}{
		"its own set": {set: 7, owner: "acme", read: smallSet, want: KeptCover{Active: 1, Claimed: 1, Busy: 1}},
		"its own set, its owner spelled otherwise": {set: 7, owner: "ACME", read: smallSet, want: KeptCover{Active: 1, Claimed: 1, Busy: 1}},
		"another set":                                                {set: 8, owner: "acme", read: smallSet},
		"its set's id under another owner":                           {set: 7, owner: "other", read: smallSet},
		"a set not recorded":                                         {owner: "acme", read: smallSet, want: KeptCover{Active: 1, Claimed: 1, Busy: 1}},
		"a set not recorded, another owner":                          {owner: "other", read: smallSet},
		"its set, an owner not recorded":                             {set: 7, read: smallSet, want: KeptCover{Active: 1, Claimed: 1, Busy: 1}},
		"a reader naming no set":                                     {set: 8, owner: "acme", read: KeptSet{}, want: KeptCover{Active: 1, Claimed: 1, Busy: 1}},
		"a reader naming its target but no set":                      {set: 7, owner: "other", read: KeptSet{Target: "acme"}, want: KeptCover{Active: 1, Claimed: 1, Busy: 1}},
		"no pool record, a set not recorded":                         {noPool: true, read: smallSet, want: KeptCover{Active: 1}},
		"no pool record, another set":                                {set: 8, noPool: true, read: smallSet},
		"a reader's owner spelled otherwise":                         {set: 7, owner: "acme", read: KeptSet{Target: "Acme", ScaleSetID: 7}, want: KeptCover{Active: 1, Claimed: 1, Busy: 1}},
		"another tier's runner of the set":                           {tier: "large", set: 7, owner: "acme", read: smallSet, want: KeptCover{Active: 1, Claimed: 1, Busy: 1}},
		"another tier's runner, its set not recorded":                {tier: "large", owner: "acme", read: smallSet},
		"another tier's runner, a reader naming no set":              {tier: "large", set: 7, owner: "acme", read: KeptSet{}},
		"another tier's runner not recorded, a reader naming no set": {tier: "large", owner: "acme", read: KeptSet{}},
		"a reader naming its set but no owner":                       {set: 7, owner: "acme", read: KeptSet{ScaleSetID: 7}, want: KeptCover{Active: 1, Claimed: 1, Busy: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			held := tc.tier
			if held == "" {
				held = "small"
			}

			a := newAllocator(t, Limits{MaxVCPU: 4, MaxMemory: 16 * config.GiB},
				[]config.Tier{tier("small", 2, 8*config.GiB), tier("large", 2, 8*config.GiB)})
			lease := reserve(t, a, held)

			if err := a.Assign(t.Context(), lease.ID, lease.Epoch, 101, 11); err != nil {
				t.Fatalf("Assign: %v", err)
			}

			if tc.owner != "" {
				if err := a.RecordLeaseGitHubTarget(t.Context(), lease.ID, lease.Epoch, tc.owner); err != nil {
					t.Fatalf("RecordLeaseGitHubTarget: %v", err)
				}
			}

			if tc.set != 0 {
				if err := a.RecordLeaseScaleSet(t.Context(), lease.ID, lease.Epoch, tc.set); err != nil {
					t.Fatalf("RecordLeaseScaleSet: %v", err)
				}
			}

			if !tc.noPool {
				runner := PoolRunner{LeaseID: lease.ID, Tier: held, LaunchRequestID: 11, RunnerName: "billet-" + lease.ID}
				if err := a.RegisterPoolRunner(t.Context(), runner); err != nil {
					t.Fatalf("RegisterPoolRunner: %v", err)
				}

				if _, err := a.StartPoolRunner(t.Context(), lease.ID, held, 77, runner.RunnerName, 22, 202,
					"actual-job", JobIdentity{}); err != nil {
					t.Fatalf("StartPoolRunner: %v", err)
				}
			}

			cover, err := a.KeptCover(t.Context(), "small", tc.read)
			if err != nil || cover != tc.want {
				t.Fatalf("KeptCover = %+v, %v; want %+v", cover, err, tc.want)
			}
		})
	}
}

// A LEASE'S SCALE SET IS WRITTEN ONCE AND FENCED: the same set again is a retry, another is a
// conflict that leaves the first, a reclaimed launch writes nothing, and no id is not a set.
func TestALeasesScaleSetIsWrittenOnceAndFenced(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, Limits{MaxVCPU: 2, MaxMemory: 8 * config.GiB},
		[]config.Tier{tier("small", 2, 8*config.GiB)})
	lease := reserve(t, a, "small")

	if err := a.Assign(t.Context(), lease.ID, lease.Epoch, 101, 11); err != nil {
		t.Fatalf("Assign: %v", err)
	}

	if err := a.RecordLeaseScaleSet(t.Context(), lease.ID, lease.Epoch, 0); err == nil ||
		!strings.Contains(err.Error(), "must be GitHub's id") {
		t.Fatalf("a scale set of 0: %v, want it refused as no set", err)
	}

	if err := a.RecordLeaseScaleSet(t.Context(), lease.ID, lease.Epoch+1, 8); !errors.Is(err, ErrFenced) {
		t.Fatalf("a scale set under another epoch: %v, want ErrFenced", err)
	}

	for _, set := range []int64{7, 7} {
		if err := a.RecordLeaseScaleSet(t.Context(), lease.ID, lease.Epoch, set); err != nil {
			t.Fatalf("RecordLeaseScaleSet(%d): %v", set, err)
		}
	}

	if err := a.RecordLeaseScaleSet(t.Context(), lease.ID, lease.Epoch, 8); !errors.Is(err, ErrConflict) {
		t.Fatalf("a second scale set: %v, want ErrConflict", err)
	}

	// NOT COUNTED UNDER THE SECOND SET, as a lease with no set recorded would be: the first was kept.
	for set, want := range map[int64]int{7: 1, 8: 0} {
		cover, err := a.KeptCover(t.Context(), "small", KeptSet{ScaleSetID: set})
		if err != nil || cover.Active != want {
			t.Fatalf("KeptCover of set %d = %+v, %v; want %d runner, the lease still recorded to set 7",
				set, cover, err, want)
		}
	}
}
