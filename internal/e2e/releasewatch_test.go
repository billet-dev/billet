package e2e

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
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
		steps = newestSteps(t, watch)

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

	// IT REFUSED EVERY LAUNCH AND CARRIED OUT NONE.
	await(t, "every launch to have been answered", func() bool {
		l := s.wire.Launches(simulatedTier)[s.node]

		return l.Open == 0 && !l.Refused.IsZero()
	})

	if l := s.wire.Launches(simulatedTier)[s.node]; !l.Carried.IsZero() || !l.Silent.IsZero() {
		t.Errorf("the host's launches are %+v, want refusals alone", l)
	}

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

// THE REASON IS A REPORT, NEVER A CONDITION: a failed launch whose reason is refused, or
// hangs, has already given its room back, and the next runner starts in it.
func TestAFailedLaunchGivesItsRoomBackWhateverBecomesOfItsReason(t *testing.T) {
	for name, fault := range map[string]string{
		"refused": `SELECT RAISE(ABORT, 'refused');`,
		// A JOIN THAT NEVER ENDS, so only the write's own bound does.
		"hangs": `SELECT RAISE(ABORT, 'it ended') WHERE (SELECT COUNT(*) FROM schema_migrations a, schema_migrations b,
			schema_migrations c, schema_migrations d, schema_migrations e WHERE a.version + b.version +
			c.version + d.version + e.version < 0) = 0;`,
	} {
		t.Run(name, func(t *testing.T) { failedLaunchGivesItsRoomBack(t, fault) })
	}
}

var unexplainedLaunch = regexp.MustCompile(`could not record that a launch failed.* lease=(\S+)`)

func failedLaunchGivesItsRoomBack(t *testing.T, fault string) {
	t.Helper()

	const request int64 = 6051

	// THE LISTENER LOGS TO THE PROCESS'S DEFAULT.
	logs, before := &lockedBuffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })

	// ROOM FOR ONE RUNNER, so a second starts only in what the first gave back.
	s, _, gate := simulatedStack(t, overTheWire, withConfigure(func(c *config.Config) {
		c.Server.MaxVCPU, c.Server.MaxMemory = 2, 2*config.GiB
	}))
	gate.failLaunch(errors.New("the kernel would not boot"), true)

	if err := s.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `CREATE TRIGGER reason_fails BEFORE UPDATE OF failure_reason ON leases
			WHEN NEW.failure_reason = '`+alloc.LaunchFailedReason+`' BEGIN `+fault+` END`)

		return err
	}); err != nil {
		t.Fatalf("break the reason's write: %v", err)
	}

	stop := s.run(t)
	defer stop()

	s.plane.queue(fakeactions.StatisticsJSON(1, 0),
		fakeactions.JobJSON("JobAvailable", request, "push", simulatedTier))
	await(t, "billet to bid for the job", func() bool { return containsID(s.plane.acquiredIDs(), request) })
	s.plane.queue(fakeactions.StatisticsJSON(0, 1),
		fakeactions.JobJSON("JobAssigned", request, "push", simulatedTier))

	// THE LOG NAMES THE LEASE whose reason was tried and not written.
	var lease string

	await(t, "a launch's reason to fail to be written", func() bool {
		found := unexplainedLaunch.FindStringSubmatch(logs.String())
		if found != nil {
			lease = found[1]
		}

		return found != nil
	})
	gate.failLaunch(nil, false)

	var phase, reason string
	if err := s.db.View(t.Context(), func(tx state.Querier) error {
		return tx.QueryRowContext(t.Context(), `SELECT phase, failure_reason FROM leases WHERE id = $1`, lease).
			Scan(&phase, &reason)
	}); err != nil {
		t.Fatalf("read lease %s: %v", lease, err)
	}

	if phase != string(alloc.PhaseFailed) || reason != "" {
		t.Errorf("the lease is %s for %q, want it failed with no reason", phase, reason)
	}

	s.awaitOneRunning(t)
}

// newestSteps is what the watch makes of the newest rollout.
func newestSteps(t *testing.T, store *rollout.Store) []rollout.WatchStep {
	t.Helper()

	newest, err := store.History(t.Context(), 1)
	if err != nil || len(newest) != 1 {
		t.Fatalf("History = %+v, %v, want one rollout", newest, err)
	}

	steps, err := store.Watch(t.Context(), &newest[0], nil)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	return steps
}

// A HOST THAT TAKES JOBS AND STARTS NONE fails nothing, and GitHub's count of what waits
// no longer has them: the plane that sent them names the host.
func TestAHostThatStartsNothingIsNamedByThePlane(t *testing.T) {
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

	// THE LAUNCH IS OPEN from when it is sent, and closed once it is over.
	if l := s.wire.Launches(simulatedTier); len(l) != 1 || l[silent] != (nodeplane.HostLaunches{Open: 1}) {
		t.Errorf("the launches are %+v, want one open on %s", l, silent)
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

	// AND WITHDRAWN SAYS NOTHING OF ITS HOST, which never took it.
	if l := s.wire.Launches(simulatedTier)[silent]; l != (nodeplane.HostLaunches{}) {
		t.Errorf("a withdrawn launch says %+v of its host, want nothing", l)
	}

	steps := newestSteps(t, rollout.New(s.db, rollout.WithClock(func() time.Time { return time.Now().Add(2 * time.Minute) })))
	if len(steps) != 2 || steps[0].LaunchFailed != 0 || steps[1].LaunchFailed != 0 {
		t.Errorf("a cancelled launch is judged %+v, want no failed launch", steps)
	}
}

// AND A HOST THAT DOES LAUNCH IS NAMED, or the test above proves nothing.
func TestAHostThatLaunchesIsNamedByThePlane(t *testing.T) {
	s, _, _ := simulatedStack(t, overTheWire)

	stop := s.run(t)
	defer stop()

	s.plane.queue(fakeactions.StatisticsJSON(1, 0),
		fakeactions.JobJSON("JobAvailable", 6201, "push", simulatedTier))
	await(t, "billet to bid for the job", func() bool { return containsID(s.plane.acquiredIDs(), 6201) })
	s.plane.queue(fakeactions.StatisticsJSON(0, 1),
		fakeactions.JobJSON("JobAssigned", 6201, "push", simulatedTier))
	s.awaitOneRunning(t)

	await(t, "the launch to be carried out", func() bool {
		l := s.wire.Launches(simulatedTier)[s.node]

		return l.Open == 0 && !l.Carried.IsZero() && l.Refused.IsZero() && l.Silent.IsZero()
	})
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
