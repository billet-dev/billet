package e2e

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/fakeactions"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/rollout"
	"github.com/billet-dev/billet/internal/state"
)

// THE TWO FAULTS A BAD RELEASE IS WATCHED FOR (#2611), planted under the real listener,
// node, plane and ledger: what each leaves in the ledger is what the watch judges by.

// A HOST WHOSE EVERY LAUNCH FAILS would hold the rollout that put its release there,
// whether its compute is held in custody or was seen started and proved gone.
func TestAReleaseWhoseLaunchesFailWouldBeHeld(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(fmt.Sprintf("started=%v", started), func(t *testing.T) { failingReleaseIsHeld(t, started) })
	}
}

func failingReleaseIsHeld(t *testing.T, started bool) {
	t.Helper()

	const jobs = 6

	// ROOM FOR EVERY JOB AT ONCE: a launch that failed keeps its room until its compute is
	// proved gone, and is judged long before that.
	s, _, gate := simulatedStack(t, overTheWire, withConfigure(func(c *config.Config) {
		c.Server.MaxVCPU, c.Server.MaxMemory = 64, 64*config.GiB
	}))
	gate.failLaunch(errors.New("the kernel would not boot"), started)

	moved := time.Now().Add(-10 * time.Minute)
	movedRollout(t, s.db, s.node, moved)

	stop := s.run(t)
	defer stop()

	// A MINUTE ON, so the minute the failures fell in is whole and is read.
	watch := rollout.New(s.db, rollout.WithClock(func() time.Time { return time.Now().Add(2 * time.Minute) }))

	for i := range jobs {
		s.plane.queue(fakeactions.StatisticsJSON(i+1, 0),
			fakeactions.JobJSON("JobAvailable", int64(6001+i), "push", simulatedTier))
	}

	for i := range jobs {
		request := int64(6001 + i)

		await(t, "billet to bid for a job", func() bool { return containsID(s.plane.acquiredIDs(), request) })
		s.plane.queue(fakeactions.StatisticsJSON(0, i+1),
			fakeactions.JobJSON("JobAssigned", request, "push", simulatedTier))
	}

	var steps []rollout.WatchStep

	await(t, "the watch to judge the failed launches", func() bool {
		var err error
		if _, steps, err = watch.Watch(t.Context()); err != nil {
			t.Fatalf("Watch: %v", err)
		}

		return len(steps) == 2 && steps[1].LaunchFailed >= 5
	})

	for i := range steps {
		step := &steps[i]
		if step.Verdict != rollout.WatchHolds || step.LaunchFailed < 5 {
			t.Errorf("the step %q is judged %s on %d failed launches, want it to hold", step.Host, step.Verdict,
				step.LaunchFailed)
		}
	}

	if steps[1].Host != s.node {
		t.Errorf("the host judged is %q, want %q", steps[1].Host, s.node)
	}

	// IT BEGAN EVERY LAUNCH AND CARRIED OUT NONE.
	await(t, "every launch to have failed", func() bool {
		hosts, err := s.alloc.HostsLaunched(t.Context(), simulatedTier, moved, nil)
		if err != nil {
			t.Fatalf("HostsLaunched: %v", err)
		}

		return len(hosts) == 0
	})

	if !started {
		return
	}

	// ITS COMPUTE IS PROVED GONE, so each lease ends, as the failure it was.
	await(t, "each failed launch's lease to end as failed", func() bool {
		var failed int
		if err := s.db.View(t.Context(), func(tx state.Querier) error {
			return tx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM leases WHERE phase = 'failed'
				AND failure_reason = '`+alloc.LaunchFailedReason+`'`).Scan(&failed)
		}); err != nil {
			t.Fatalf("count the failed leases: %v", err)
		}

		return failed == jobs
	})
}

// THE REASON IS A REPORT, NEVER A CONDITION: a failed launch whose reason cannot be
// written still gives its room back on the proof its compute is gone.
func TestAFailedLaunchWhoseReasonCannotBeWrittenStillEndsItsLease(t *testing.T) {
	const request int64 = 6051

	s, _, gate := simulatedStack(t, overTheWire)
	gate.failLaunch(errors.New("the kernel would not boot"), true)

	if err := s.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `CREATE TRIGGER reason_refused BEFORE UPDATE OF failure_reason ON leases
			WHEN NEW.failure_reason = '`+alloc.LaunchFailedReason+`' BEGIN SELECT RAISE(ABORT, 'refused'); END`)

		return err
	}); err != nil {
		t.Fatalf("refuse the reason: %v", err)
	}

	stop := s.run(t)
	defer stop()

	s.plane.queue(fakeactions.StatisticsJSON(1, 0),
		fakeactions.JobJSON("JobAvailable", request, "push", simulatedTier))
	await(t, "billet to bid for the job", func() bool { return containsID(s.plane.acquiredIDs(), request) })
	s.plane.queue(fakeactions.StatisticsJSON(0, 1),
		fakeactions.JobJSON("JobAssigned", request, "push", simulatedTier))

	var phase, reason string

	await(t, "the lease of the failed launch to end", func() bool {
		err := s.db.View(t.Context(), func(tx state.Querier) error {
			return tx.QueryRowContext(t.Context(), `SELECT phase, failure_reason FROM leases
				ORDER BY created_at LIMIT 1`).Scan(&phase, &reason)
		})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("read the lease: %v", err)
		}

		return phase == string(alloc.PhaseDone) || phase == string(alloc.PhaseFailed)
	})

	// WITHOUT ITS REASON, or the refusal above never happened and this proves nothing.
	if reason != "" {
		t.Errorf("the lease ended %s for %q, though its reason was refused", phase, reason)
	}
}

// A HOST THAT TAKES JOBS AND STARTS NONE fails nothing, and GitHub's count of what waits
// no longer has them: the ledger names the host that was asked.
func TestAHostThatStartsNothingIsNamedByTheLedger(t *testing.T) {
	const (
		request     int64 = 6101
		silent            = "silent-1"
		incarnation       = "0123456789abcdef0123456789abcdef"
	)

	s, _, _ := simulatedStack(t, overTheWire, func(c *stackConfig) { c.noFirstNode = true })

	deployment, err := state.DeploymentID(s.dir)
	if err != nil {
		t.Fatalf("DeploymentID: %v", err)
	}
	registerSilentHost(t, s.wireAddr, deployment, silent, incarnation)

	began := time.Now().Add(-time.Minute)
	stop := s.run(t)
	defer stop()

	// WITHDRAWN BEFORE THE PLANE STOPS, as TestAStrandedJob's silent host is, or its launch
	// is held for its ten-minute timeout.
	defer func() {
		if err := s.wire.Withdraw(context.WithoutCancel(t.Context()), silent, incarnation); err != nil &&
			!errors.Is(err, nodeplane.ErrUnregistered) {
			t.Errorf("withdraw the silent host: %v", err)
		}
	}()

	s.plane.queue(fakeactions.StatisticsJSON(1, 0),
		fakeactions.JobJSON("JobAvailable", request, "push", simulatedTier))
	await(t, "billet to bid for the job", func() bool { return containsID(s.plane.acquiredIDs(), request) })
	s.plane.queue(fakeactions.StatisticsJSON(0, 1),
		fakeactions.JobJSON("JobAssigned", request, "push", simulatedTier))
	await(t, "the launch to reach the host's queue", func() bool { return s.wire.QueuedLaunchForTest(silent, request) })

	asked, err := s.alloc.HostsAsked(t.Context(), simulatedTier, began)
	if err != nil || asked[silent] != 1 || len(asked) != 1 {
		t.Errorf("the hosts asked are %v, %v, want one job on %s", asked, err, silent)
	}

	if hosts, err := s.alloc.HostsLaunched(t.Context(), simulatedTier, began, s.wire.OpenLaunches(simulatedTier)); err != nil || len(hosts) != 0 {
		t.Errorf("the hosts that launched are %v, %v, want none", hosts, err)
	}

	// THE LAUNCH IS OPEN from when it is sent, and closed once it is over.
	if open := s.wire.OpenLaunches(simulatedTier); len(open) != 1 || !slices.Contains(slices.Collect(maps.Values(open)), silent) {
		t.Errorf("the open launches are %v, want one on %s", open, silent)
	}

	// GITHUB CANCELS THE JOB before the host takes it: the lease ends with the reason a
	// failed launch has, and no release failed it.
	movedRollout(t, s.db, silent, began.Add(-10*time.Minute))
	s.plane.queue(fakeactions.StatisticsJSON(0, 0), fakeactions.JobFields{Result: "canceled"}.Apply(
		fakeactions.JobJSON("JobCompleted", request, "push", simulatedTier)))
	await(t, "the withdrawn launch's lease to end", func() bool {
		misses, err := s.alloc.LaunchMisses(t.Context(), began, alloc.LaunchMissCursor{}, 10)

		return err == nil && len(misses) == 1
	})

	if open := s.wire.OpenLaunches(simulatedTier); len(open) != 0 {
		t.Errorf("a launch that is over is open: %v", open)
	}

	_, steps, err := rollout.New(s.db, rollout.WithClock(func() time.Time { return time.Now().Add(2 * time.Minute) })).
		Watch(t.Context())
	if err != nil || len(steps) != 2 || steps[0].LaunchFailed != 0 || steps[1].LaunchFailed != 0 {
		t.Errorf("a cancelled launch is judged %+v, %v, want no failed launch", steps, err)
	}
}

// AND A HOST THAT DOES LAUNCH IS NAMED, or the test above proves nothing.
func TestAHostThatLaunchesIsNamedByTheLedger(t *testing.T) {
	s, _, _ := simulatedStack(t, overTheWire)
	began := time.Now().Add(-time.Minute)

	stop := s.run(t)
	defer stop()

	s.plane.queue(fakeactions.StatisticsJSON(1, 0),
		fakeactions.JobJSON("JobAvailable", 6201, "push", simulatedTier))
	await(t, "billet to bid for the job", func() bool { return containsID(s.plane.acquiredIDs(), 6201) })
	s.plane.queue(fakeactions.StatisticsJSON(0, 1),
		fakeactions.JobJSON("JobAssigned", 6201, "push", simulatedTier))
	s.awaitOneRunning(t)

	await(t, "the launch to be carried out", func() bool {
		hosts, err := s.alloc.HostsLaunched(t.Context(), simulatedTier, began, s.wire.OpenLaunches(simulatedTier))
		if err != nil {
			t.Fatalf("HostsLaunched: %v", err)
		}

		return slices.Equal(hosts, []string{s.node})
	})

	if asked, err := s.alloc.HostsAsked(t.Context(), simulatedTier, began); err != nil || len(asked) != 0 {
		t.Errorf("the hosts asked and not launching are %v, %v, want none", asked, err)
	}
}

// movedRollout records a rollout whose control plane and one host moved at at.
func movedRollout(t *testing.T, db *state.DB, host string, at time.Time) {
	t.Helper()

	const release = "v99.0.0"

	r, err := rollout.New(db, rollout.WithClock(func() time.Time { return at })).Start(t.Context(),
		rollout.StartRequest{Channel: "stable", TargetVersion: release, TargetDigest: strings.Repeat("a", 64),
			PriorVersion: "v98.0.0", Policy: rollout.DefaultPolicy(), CreatedBy: "a test", Nodes: []string{host}})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	stamp := at.UTC().Format(time.RFC3339Nano)

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, step := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO release_watermark (id, release, recorded_at) VALUES (1, $1, $2)
				ON CONFLICT (id) DO UPDATE SET release = excluded.release, recorded_at = excluded.recorded_at`,
				[]any{release, stamp}},
			{`UPDATE rollouts SET controller_phase = 'committed' WHERE id = $1`, []any{r.ID}},
			{`UPDATE rollout_nodes SET phase = 'committed', updated_at = $1 WHERE node = $2`, []any{stamp, host}},
		} {
			if _, err := tx.ExecContext(t.Context(), step.query, step.args...); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("record the rollout's steps: %v", err)
	}
}

// failLaunch makes every Launch from now fail with err, after its compute started where
// started says so.
func (g *gatedProvider) failLaunch(err error, started bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.launchErr, g.launchStarts = err, started
}

func (g *gatedProvider) Launch(ctx context.Context, spec provider.Spec) (*provider.Instance, error) {
	g.mu.Lock()
	failed, starts := g.launchErr, g.launchStarts
	g.mu.Unlock()

	if failed != nil && !starts {
		return nil, failed
	}

	inst, err := g.Provider.Launch(ctx, spec)
	if failed != nil && err == nil {
		return nil, failed
	}

	return inst, err
}

// await waits up to thirty seconds for what a test needs to have happened.
func await(t *testing.T, what string, happened func() bool) {
	t.Helper()

	for deadline := time.Now().Add(30 * time.Second); !happened(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited 30 s for %s", what)
		}
	}
}
