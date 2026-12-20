package alloc

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// WHAT COVERS A SCALE SET'S KEPT ASSIGNMENTS IS ITS OWN RUNNERS (#1198). A lease whose runner the
// plane registered to another set, or to the same id under another owner, covers none of them and
// counts in none of the three sums; one whose set or owner is not recorded is counted as the set's,
// as every lease was before, and so is every lease when the reader names no set. A lease with no
// pool record still counts as a runner, never as claimed.
func TestAKeptAssignmentIsCoveredOnlyByItsOwnScaleSetsRunners(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		set    int64
		owner  string
		noPool bool
		read   KeptSet
		want   KeptCover
	}{
		"its own set": {set: 7, owner: "acme", read: smallSet, want: KeptCover{Active: 1, Claimed: 1, Busy: 1}},
		"its own set, its owner spelled otherwise": {set: 7, owner: "ACME", read: smallSet, want: KeptCover{Active: 1, Claimed: 1, Busy: 1}},
		"another set":                        {set: 8, owner: "acme", read: smallSet},
		"its set's id under another owner":   {set: 7, owner: "other", read: smallSet},
		"a set not recorded":                 {owner: "acme", read: smallSet, want: KeptCover{Active: 1, Claimed: 1, Busy: 1}},
		"its set, an owner not recorded":     {set: 7, read: smallSet, want: KeptCover{Active: 1, Claimed: 1, Busy: 1}},
		"a reader naming no set":             {set: 8, owner: "acme", read: KeptSet{}, want: KeptCover{Active: 1, Claimed: 1, Busy: 1}},
		"no pool record, a set not recorded": {noPool: true, read: smallSet, want: KeptCover{Active: 1}},
		"no pool record, another set":        {set: 8, noPool: true, read: smallSet},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a := newAllocator(t, Limits{MaxVCPU: 2, MaxMemory: 8 * config.GiB},
				[]config.Tier{tier("small", 2, 8*config.GiB)})
			lease := reserve(t, a, "small")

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
				runner := PoolRunner{LeaseID: lease.ID, Tier: "small", LaunchRequestID: 11, RunnerName: "billet-" + lease.ID}
				if err := a.RegisterPoolRunner(t.Context(), runner); err != nil {
					t.Fatalf("RegisterPoolRunner: %v", err)
				}

				if _, err := a.StartPoolRunner(t.Context(), lease.ID, "small", 77, runner.RunnerName, 22, 202,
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

	if err := a.RecordLeaseScaleSet(t.Context(), lease.ID, lease.Epoch, 0); err == nil {
		t.Fatal("a scale set of 0 was recorded")
	}

	if err := a.RecordLeaseScaleSet(t.Context(), lease.ID, lease.Epoch+1, 7); !errors.Is(err, ErrFenced) {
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
