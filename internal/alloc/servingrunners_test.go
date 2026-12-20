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

			serving, _, err := a.ServingRunnersAt(t.Context(), "linux")
			if err != nil || serving != tc.serving {
				t.Fatalf("ServingRunnersAt = %d, %v; want %d", serving, err, tc.serving)
			}
		})
	}
}
