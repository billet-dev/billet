package fleetops

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
)

// A FORCED RELEASE SAYS THAT IT ENDS NO MACHINE, before it says what it did, whether the
// lease is released on the spot or its holder is asked (#2679).
func TestAForcedReleaseSaysItEndsNoMachine(t *testing.T) {
	t.Parallel()

	for _, held := range []struct {
		phase alloc.Phase
		did   string
	}{
		{alloc.PhaseQuarantine, "Released "},
		{alloc.PhaseCustody, "Asked node "},
	} {
		t.Run(string(held.phase), func(t *testing.T) {
			t.Parallel()

			db, cfgPath := drainFixture(t)
			cfg := loadFixtureConfig(t, cfgPath)
			lease := outstandingLease(t, db, cfg)
			a := cordonFixtureAllocator(t, db, cfg)

			if err := a.Advance(t.Context(), lease.ID, lease.Epoch, alloc.PhaseLaunching); err != nil {
				t.Fatalf("advance to launching: %v", err)
			}

			if held.phase == alloc.PhaseCustody {
				if err := a.Advance(t.Context(), lease.ID, lease.Epoch, alloc.PhaseCustody); err != nil {
					t.Fatalf("advance to custody: %v", err)
				}
			} else {
				late, err := alloc.New(db, alloc.Limits{
					MaxVCPU: cfg.Server.MaxVCPU, MaxMemory: cfg.Server.MaxMemory, Nodes: cfg.NodePolicies(),
				}, cfg.Tiers, alloc.WithClock(func() time.Time { return time.Now().Add(24 * time.Hour) }))
				if err != nil {
					t.Fatalf("allocator: %v", err)
				}

				if _, err := late.Reap(t.Context()); err != nil {
					t.Fatalf("reap: %v", err)
				}
			}

			if now, err := a.Lease(t.Context(), lease.ID); err != nil || now.Phase != held.phase {
				t.Fatalf("the lease is %+v (err %v), want it in %s", now, err, held.phase)
			}

			env, out := captureEnv()
			if err := cmdLeasesRelease(t.Context(), env, []string{lease.ID, "--force", "--config", cfgPath}); err != nil {
				t.Fatalf("release: %v\n%s", err, out)
			}

			warned := strings.Index(out.String(), "This ends no machine. If the job's machine is still running")
			did := strings.Index(out.String(), held.did)

			if warned < 0 || did < 0 || warned > did || !strings.Contains(out.String(), "#before-you-force-a-release") {
				t.Errorf("it says, warning at %d and what it did at %d:\n%s", warned, did, out)
			}
		})
	}
}

// AND BEFORE IT ACTS, which one that fails shows: the warning is out and nothing was done.
func TestAForcedReleaseWarnsBeforeItActs(t *testing.T) {
	t.Parallel()

	_, cfgPath := drainFixture(t)
	env, out := captureEnv()

	err := cmdLeasesRelease(t.Context(), env, []string{"no-such-lease", "--force", "--config", cfgPath})
	if !errors.Is(err, alloc.ErrLeaseNotFound) || !strings.HasPrefix(out.String(), "This ends no machine.") {
		t.Errorf("err = %v, want the lease not found, after the warning:\n%s", err, out)
	}
}
