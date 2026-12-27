package alloc

import (
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// A POOL MEMBER BEING RETIRED WITH NO JOB OF GITHUB'S ON IT SERVES NOTHING, AND ONE THAT MAY STILL RUN ITS
// JOB SERVES IT (#1199). ServingRunnersAt leaves out a retiring member never bound to a job, and one whose
// job's result is recorded; it counts one bound to a job with no result (a contradictory start
// quarantined, a node's removal), which GitHub's count still includes, and a busy one. A deregistered
// member is already outside the count, and is never subtracted twice.
func TestServingRunnersLeaveOutOnlyARetiringMemberWithNoJob(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		bind, result, retire, deregister bool
		serving                          int
	}{
		"idle":                                   {serving: 1},
		"busy":                                   {bind: true, serving: 1},
		"retiring, never bound":                  {retire: true, serving: 0},
		"retiring, its job's result recorded":    {bind: true, result: true, retire: true, serving: 0},
		"retiring, its job with no result":       {bind: true, retire: true, serving: 1},
		"retiring and deregistered, never bound": {retire: true, deregister: true, serving: 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a := newAllocator(t, Limits{MaxVCPU: 2, MaxMemory: 4 * config.GiB},
				[]config.Tier{tier("linux", 2, 4*config.GiB)})
			lease := reserve(t, a, "linux")

			if err := a.Assign(t.Context(), lease.ID, lease.Epoch, 101, 11); err != nil {
				t.Fatalf("Assign: %v", err)
			}

			runner := PoolRunner{LeaseID: lease.ID, Tier: "linux", LaunchRequestID: 11, RunnerName: "billet-" + lease.ID}
			if err := a.RegisterPoolRunner(t.Context(), runner); err != nil {
				t.Fatalf("RegisterPoolRunner: %v", err)
			}

			if tc.bind {
				if _, err := a.StartPoolRunner(t.Context(), lease.ID, "linux", 77, runner.RunnerName, 22, 202,
					"actual-job", JobIdentity{}); err != nil {
					t.Fatalf("StartPoolRunner: %v", err)
				}
			}

			if tc.result {
				if err := a.RecordJobResult(t.Context(), lease.ID, "succeeded", 202); err != nil {
					t.Fatalf("RecordJobResult: %v", err)
				}
			}

			if tc.retire {
				if err := a.RetirePoolRunner(t.Context(), lease.ID); err != nil {
					t.Fatalf("RetirePoolRunner: %v", err)
				}
			}

			if tc.deregister {
				if err := a.MarkDeregistered(t.Context(), lease.ID); err != nil {
					t.Fatalf("MarkDeregistered: %v", err)
				}
			}

			counted, err := a.ServingRunnersAt(t.Context(), "linux", KeptSet{})
			if err != nil || counted.Serving != tc.serving {
				t.Fatalf("ServingRunnersAt = %+v, %v; want %d serving", counted, err, tc.serving)
			}
		})
	}
}

// WHAT SERVES A SCALE SET AFTER A RUNS_ON SWAP (#2376). Read by tier linux on set 7 under owner acme: a
// lease of the tier recorded to another set serves none of it (Elsewhere, left out of Serving, never
// twice beside a retiring member's subtraction); another tier's lease recorded to set 7 under its
// owner is Borrowed, apart from Serving; a lease whose set is not recorded is its own tier's, unless
// its owner is recorded and is another's (#2666); and a reader naming no set counts its tier's every runner as its own and borrows none.
func TestServingRunnersCountTheSetAfterARunsOnSwap(t *testing.T) {
	t.Parallel()

	onSet := KeptSet{Target: "acme", ScaleSetID: 7}

	for name, tc := range map[string]struct {
		tier, owner                     string
		set                             int64
		retire, ended, done, deregister bool
		read                            KeptSet
		serving, borrowed, elsewhere    int
	}{
		"its own, not recorded":                               {tier: "linux", read: onSet, serving: 1},
		"its own, on its set":                                 {tier: "linux", set: 7, owner: "acme", read: onSet, serving: 1},
		"its own, of a set it left":                           {tier: "linux", set: 8, owner: "acme", read: onSet, elsewhere: 1},
		"its own, of this number on the target it left":       {tier: "linux", set: 7, owner: "else", read: onSet, elsewhere: 1},
		"its own, on the target it left, set not recorded":    {tier: "linux", owner: "else", read: onSet, elsewhere: 1},
		"its own, on the target it left, retiring":            {tier: "linux", set: 7, owner: "else", retire: true, read: onSet},
		"its own, its target spelled otherwise":               {tier: "linux", set: 7, owner: "Acme", read: onSet, serving: 1},
		"a reader's target spelled otherwise":                 {tier: "linux", set: 7, owner: "acme", read: KeptSet{Target: "Acme", ScaleSetID: 7}, serving: 1},
		"a reader naming its target but no set":               {tier: "linux", set: 7, owner: "else", read: KeptSet{Target: "acme"}, serving: 1},
		"its own, on its set, its target not recorded":        {tier: "linux", set: 7, read: onSet, serving: 1},
		"a reader naming no owner, its own on this set":       {tier: "linux", set: 7, owner: "else", read: KeptSet{ScaleSetID: 7}, serving: 1},
		"its own, of a set it left, retiring":                 {tier: "linux", set: 8, owner: "acme", retire: true, read: onSet},
		"another tier's, on this set":                         {tier: "other", set: 7, owner: "acme", read: onSet, borrowed: 1},
		"another tier's, on this set, any owner":              {tier: "other", set: 7, read: onSet, borrowed: 1},
		"another tier's, under another owner":                 {tier: "other", set: 7, owner: "else", read: onSet},
		"another tier's, on this set, retiring":               {tier: "other", set: 7, owner: "acme", retire: true, read: onSet},
		"another tier's, not recorded":                        {tier: "other", owner: "acme", read: onSet},
		"a reader naming no set, its own of 8":                {tier: "linux", set: 8, owner: "acme", serving: 1},
		"a reader naming no set, another's of 7":              {tier: "other", set: 7, owner: "acme"},
		"a reader naming no set, another's not recorded":      {tier: "other", owner: "acme"},
		"another tier's, of another set":                      {tier: "other", set: 8, owner: "acme", read: onSet},
		"a reader naming no owner, another's":                 {tier: "other", set: 7, owner: "acme", read: KeptSet{ScaleSetID: 7}, borrowed: 1},
		"another tier's, its owner spelled otherwise":         {tier: "other", set: 7, owner: "Acme", read: onSet, borrowed: 1},
		"its own, of a set it left, deregistered":             {tier: "linux", set: 8, owner: "acme", deregister: true, read: onSet},
		"its own, of a set it left, released":                 {tier: "linux", set: 8, owner: "acme", done: true, read: onSet},
		"its own, of a set it left, retiring with its result": {tier: "linux", set: 8, owner: "acme", retire: true, ended: true, read: onSet},
		"another's, on this set, retiring with its result":    {tier: "other", set: 7, owner: "acme", retire: true, ended: true, read: onSet},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a := newAllocator(t, Limits{MaxVCPU: 4, MaxMemory: 8 * config.GiB},
				[]config.Tier{tier("linux", 2, 4*config.GiB), tier("other", 2, 4*config.GiB)})
			lease := reserve(t, a, tc.tier)

			if err := a.Assign(t.Context(), lease.ID, lease.Epoch, 101, 11); err != nil {
				t.Fatalf("Assign: %v", err)
			}

			if err := a.RegisterPoolRunner(t.Context(), PoolRunner{LeaseID: lease.ID, Tier: tc.tier, LaunchRequestID: 11,
				RunnerName: "billet-" + lease.ID}); err != nil {
				t.Fatalf("RegisterPoolRunner: %v", err)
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

			if tc.ended {
				if _, err := a.StartPoolRunner(t.Context(), lease.ID, tc.tier, 77, "billet-"+lease.ID, 22, 202, "job",
					JobIdentity{}); err != nil {
					t.Fatalf("StartPoolRunner: %v", err)
				}

				if err := a.RecordJobResult(t.Context(), lease.ID, "succeeded", 202); err != nil {
					t.Fatalf("RecordJobResult: %v", err)
				}
			}

			if tc.retire {
				if err := a.RetirePoolRunner(t.Context(), lease.ID); err != nil {
					t.Fatalf("RetirePoolRunner: %v", err)
				}
			}

			if tc.deregister {
				if err := a.MarkDeregistered(t.Context(), lease.ID); err != nil {
					t.Fatalf("MarkDeregistered: %v", err)
				}
			}

			if tc.done {
				if err := a.Release(t.Context(), lease.ID, lease.Epoch, PhaseDone); err != nil {
					t.Fatalf("Release: %v", err)
				}
			}

			got, err := a.ServingRunnersAt(t.Context(), "linux", tc.read)
			if err != nil || got.Serving != tc.serving || got.Borrowed != tc.borrowed || got.Elsewhere != tc.elsewhere {
				t.Fatalf("ServingRunnersAt = %+v, %v; want %d serving, %d borrowed, %d elsewhere", got, err,
					tc.serving, tc.borrowed, tc.elsewhere)
			}
		})
	}
}
