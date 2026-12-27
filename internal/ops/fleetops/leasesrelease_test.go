package fleetops

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
)

const endsNoMachine = "This ends no machine. If the job's machine is still running, a second job can be\n" +
	"started in its room. How to check: https://billet.readthedocs.io/en/latest/operating/" +
	"troubleshooting.html#before-you-force-a-release\n\n"

// atFirstWrite is a command's output that calls first before it takes anything.
type atFirstWrite struct {
	bytes.Buffer

	first func()
}

func (w *atFirstWrite) Write(p []byte) (int, error) {
	if w.first != nil {
		w.first()
		w.first = nil
	}

	return w.Buffer.Write(p)
}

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

			// THE LEDGER AS THE WARNING IS WRITTEN: nothing has been done yet.
			env, _ := captureEnv()
			out := &atFirstWrite{first: func() {
				now, err := a.Lease(t.Context(), lease.ID)
				if err != nil || now.Phase != held.phase || now.ForceRelease {
					t.Errorf("as it warns, the lease is %+v (err %v), want it untouched", now, err)
				}
			}}
			env.Stdout = out

			if err := cmdLeasesRelease(t.Context(), env, []string{lease.ID, "--force", "--config", cfgPath}); err != nil {
				t.Fatalf("release: %v\n%s", err, out)
			}

			if !strings.HasPrefix(out.String(), endsNoMachine+held.did) {
				t.Errorf("it says, want the warning and then %q:\n%s", held.did, out)
			}
		})
	}
}
