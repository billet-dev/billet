package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/state"
)

// failedLaunch is one launch that failed while the ledger could not say whether it had
// registered a runner.
type failedLaunch struct {
	db       *state.DB
	a        *alloc.Allocator
	l        *Listener
	runner   *journaledFailureRunner
	registry *fakeRunnerRegistry
	lease    *alloc.Lease
	now      time.Time
	// node is where the launch was put, and holder what that node answers a destroy bound to it.
	node   string
	holder error
	// bound is each destroy asked of the node that holds the lease.
	bound []string
	// failure is what the launch answers where broken set it, and otherwise no space left.
	failure error
	// asked runs while the node is asked, and clocked whenever the allocator reads its clock.
	asked   func()
	clocked func()
}

const failedLaunchRequest = 11

// newFailedLaunch fails one launch. registered says whether it had registered a runner, and
// broken stops the ledger answering before the listener asks.
func newFailedLaunch(t *testing.T, registered bool, broken func(*failedLaunch) error) *failedLaunch {
	t.Helper()

	f := &failedLaunch{db: openState(t), registry: &fakeRunnerRegistry{}, now: time.Now()}
	tiers := []config.Tier{tier("billet-4vcpu-a")}

	a, err := alloc.New(f.db, alloc.Limits{MaxVCPU: 4, MaxMemory: 16 * config.GiB}, tiers,
		alloc.WithClock(func() time.Time {
			if f.clocked != nil {
				f.clocked()
			}

			return f.now
		}))
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}
	registerDefaultHosts(t, a)

	f.a, f.runner = a, &journaledFailureRunner{allocator: a}
	f.l = NewListener(a, tiers[0].Label, &fakeSession{}, WithRunnerRegistry(f.registry),
		WithCleanupRetryPacing(0, 0), WithCompletionStore(f.db),
		WithRunner(&failingLaunch{journaledFailureRunner: f.runner, f: f, registered: registered,
			then: func() error { return broken(f) }}))
	f.lease = holdRunning(t, f.l, a, tiers[0].Label, failedLaunchRequest)

	if err := f.l.launch(t.Context(), f.lease,
		dispatch.Job{RequestID: failedLaunchRequest, RunID: 101, JobID: "job-11"}); err != nil {
		t.Fatalf("a failed launch stopped the listener: %v", err)
	}

	f.stillHeld(t, "after the question failed")
	if len(f.l.cleanupWake) != 1 {
		t.Fatal("the cleanup loop was not woken to ask again")
	}

	return f
}

// failingLaunch registers a runner or does not, stops the ledger answering, and fails.
type failingLaunch struct {
	*journaledFailureRunner
	f          *failedLaunch
	registered bool
	then       func() error
}

func (r *failingLaunch) DestroyCompletedBound(_ context.Context, request int64, result, leaseID, node string,
	epoch int64, outcome alloc.Phase, _ dispatch.CacheAuthority,
) error {
	r.f.bound = append(r.f.bound, holderAsk(request, leaseID, node, epoch, outcome, result))
	if r.f.asked != nil {
		r.f.asked()
	}

	return r.f.holder
}

func (r *failingLaunch) Launch(ctx context.Context, lease *alloc.Lease, job dispatch.Job) error {
	if err := r.f.a.Bind(ctx, lease.ID, lease.Epoch, lease.TargetNode); err != nil {
		return errors.Join(dispatch.ErrCustody, err)
	}
	if err := r.f.a.Advance(ctx, lease.ID, lease.Epoch, alloc.PhaseLaunching); err != nil {
		return errors.Join(dispatch.ErrCustody, err)
	}
	// THE LEDGER'S LEASE NAMES THE NODE and the listener's copy does not, as in production.
	r.f.node = lease.TargetNode

	failed := errors.New("no space left on device")
	if r.registered {
		failed = r.journaledFailureRunner.Launch(ctx, lease, job)
	}

	if err := r.then(); err != nil {
		return errors.Join(dispatch.ErrCustody, err)
	}
	if r.f.failure != nil {
		return r.f.failure
	}

	return failed
}

func (f *failedLaunch) exec(statement string) error { return execAll(f.db, statement) }

func execAll(db *state.DB, statements ...string) error {
	return db.Tx(context.Background(), func(tx *sql.Tx) error {
		for _, statement := range statements {
			if _, err := tx.ExecContext(context.Background(), statement); err != nil {
				return fmt.Errorf("%s: %w", statement, err)
			}
		}

		return nil
	})
}

// refuseWrites has the ledger refuse every write of one kind to a table, on either engine, until
// allowWrites.
func refuseWrites(db *state.DB, write, table string) error {
	trigger := `CREATE TRIGGER refuse_` + table + ` BEFORE ` + write + ` ON ` + table
	if onPostgres() {
		return execAll(db, `CREATE FUNCTION refuse_`+table+`() RETURNS trigger LANGUAGE plpgsql AS
			$$ BEGIN RAISE EXCEPTION 'refused by the test'; END $$`,
			trigger+` FOR EACH ROW EXECUTE FUNCTION refuse_`+table+`()`)
	}

	return execAll(db, trigger+` BEGIN SELECT RAISE(ABORT, 'refused by the test'); END`)
}

func allowWrites(db *state.DB, table string) error {
	if onPostgres() {
		return execAll(db, `DROP TRIGGER refuse_`+table+` ON `+table, `DROP FUNCTION refuse_`+table+`()`)
	}

	return execAll(db, `DROP TRIGGER refuse_`+table)
}

// unread takes the pool's rows away, so no question about a registration is answered.
func (f *failedLaunch) unread() error {
	return f.exec(`ALTER TABLE pool_runners RENAME TO pool_runners_away`)
}

func (f *failedLaunch) readable(t *testing.T) {
	t.Helper()

	if err := f.exec(`ALTER TABLE pool_runners_away RENAME TO pool_runners`); err != nil {
		t.Fatalf("give the pool's rows back: %v", err)
	}
}

// completes parks GitHub's completion of a job on the launch's runner, recorded first as a message's is.
func (f *failedLaunch) completes(t *testing.T, jobID, result string) {
	t.Helper()

	f.l.backgroundLaunches = true
	job := dispatch.Job{RequestID: failedLaunchRequest, RunID: 101, JobID: jobID, Result: result, CompletionID: 5,
		RunnerName: provider.InstanceName(f.lease.ID)}
	if _, err := f.l.recordCompletion(t.Context(), job); err != nil {
		t.Fatalf("recordCompletion: %v", err)
	}
	if !f.l.parkCompletion(t.Context(), job) {
		t.Fatal("the completion was not parked, so this proves nothing")
	}
}

// settle runs the cleanup loop's passes.
func (f *failedLaunch) settle(t *testing.T) {
	t.Helper()

	for range 3 {
		f.l.retryCleanup(t.Context())
		f.l.attempts.Wait()
	}
}

// started has GitHub's start of a job on the launch's runner recorded.
func (f *failedLaunch) started(t *testing.T, request int64, jobID string) {
	t.Helper()

	if _, err := f.a.StartPoolRunner(t.Context(), f.lease.ID, f.l.tier, 91, f.runner.name,
		request, 101, jobID, alloc.JobIdentity{}); err != nil {
		t.Fatalf("StartPoolRunner: %v", err)
	}
}

// completion is the one completion on record.
func (f *failedLaunch) completion(t *testing.T) state.PendingCompletion {
	t.Helper()

	pending, err := f.db.PendingCompletions(t.Context(), f.l.tier)
	if err != nil || len(pending) != 1 {
		t.Fatalf("the completions on record = %+v, %v, want one", pending, err)
	}

	return pending[0]
}

// stillHeld holds that the lease is charged, renewed by this listener, and owed an answer.
func (f *failedLaunch) stillHeld(t *testing.T, when string) {
	t.Helper()

	if _, err := f.a.Lease(t.Context(), f.lease.ID); err != nil {
		t.Fatalf("%s the lease is gone, though a runner may be registered on it: %v", when, err)
	}

	f.l.mu.Lock()
	defer f.l.mu.Unlock()

	if f.l.running[failedLaunchRequest] == nil {
		t.Fatalf("%s nothing renews the lease", when)
	}
	if entry := underNumber(f.l, failedLaunchRequest); entry == nil || !entry.launchUnsettled {
		t.Fatalf("%s nothing will ask again: entry = %+v", when, entry)
	}
}

// settled holds that the capacity is back and that the listener keeps nothing of the launch.
func (f *failedLaunch) settled(t *testing.T) {
	t.Helper()

	usage, err := f.a.Usage(t.Context())
	if err != nil || usage.Leases != 0 {
		t.Errorf("usage once the question was answered = %+v, %v, want no lease", usage, err)
	}

	f.l.mu.Lock()
	defer f.l.mu.Unlock()

	if f.l.running[failedLaunchRequest] != nil || underNumber(f.l, failedLaunchRequest) != nil {
		t.Error("the listener still holds the request, so it is refused for the life of the process")
	}
	if len(f.l.gone) != 0 {
		t.Errorf("the listener still remembers %v once it is settled", f.l.gone)
	}
}

func (f *failedLaunch) outcomes(t *testing.T, want alloc.Phase) {
	t.Helper()

	got, err := f.a.HistoryOutcomesForRequest(t.Context(), failedLaunchRequest)
	if err != nil {
		t.Fatalf("HistoryOutcomesForRequest: %v", err)
	}
	if !slices.Equal(got, []string{string(want)}) {
		t.Errorf("the lease is archived as %v, want %s", got, want)
	}
}

func TestAFailedLaunchThatRegisteredNothingIsReleasedOnceTheLedgerAnswers(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, false, (*failedLaunch).unread)

	for range 3 {
		f.l.retryCleanup(t.Context())
		f.stillHeld(t, "after another question failed")
	}

	f.readable(t)
	f.l.retryCleanup(t.Context())

	f.settled(t)
	f.outcomes(t, alloc.PhaseFailed)

	if len(f.runner.destroyed) != 0 || len(f.registry.names) != 0 {
		t.Errorf("destroyed %v and removed %v for a launch that started and registered nothing",
			f.runner.destroyed, f.registry.names)
	}

	var reason, job string
	if err := f.db.View(t.Context(), func(tx state.Querier) error {
		return tx.QueryRowContext(t.Context(),
			`SELECT failure_reason, github_job_id FROM job_history WHERE lease_id = $1`, f.lease.ID).Scan(&reason, &job)
	}); err != nil || reason != alloc.LaunchFailedReason || job != "job-11" {
		t.Errorf("the failure is explained as %q for job %q, %v, want %q for job-11", reason, job, err,
			alloc.LaunchFailedReason)
	}
}

// A LAUNCH TAKEN BACK BEFORE ANY HOST TOOK IT IS STILL CONCLUDED AS WITHDRAWN (#2775) when the
// ledger could not say at first what it had registered, whether its question ends on a retry
// or with the completion of the cancelled job.
func TestAWithdrawnLaunchParkedUnsettledIsConcludedAsWithdrawn(t *testing.T) {
	t.Parallel()

	for name, completed := range map[string]bool{"a retry": false, "a completion": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFailedLaunch(t, false, func(f *failedLaunch) error {
				f.failure = dispatch.ErrWithdrawn

				return f.unread()
			})
			f.readable(t)
			if completed {
				f.completes(t, "job-11", "canceled")
			}
			f.settle(t)

			if outcome, err := f.a.HistoryOutcome(t.Context(), f.lease.ID); err != nil ||
				outcome != alloc.ConclusionWithdrawn {
				t.Errorf("history outcome = %q, %v; want withdrawn", outcome, err)
			}
			if reason, err := f.a.HistoryFailureReason(t.Context(), f.lease.ID); err != nil ||
				reason != alloc.LaunchFailedReason {
				t.Errorf("history reason = %q, %v; want %q", reason, err, alloc.LaunchFailedReason)
			}
		})
	}
}

func TestAFailedLaunchThatRegisteredARunnerIsRetiredOnceTheLedgerAnswers(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		broken func(*failedLaunch) error
		mended func(*testing.T, *failedLaunch)
	}{
		"the registration could not be read": {
			broken: (*failedLaunch).unread,
			mended: func(t *testing.T, f *failedLaunch) {
				t.Helper()
				f.readable(t)
			},
		},
		"it could not be claimed": {
			broken: func(f *failedLaunch) error {
				return refuseWrites(f.db, "UPDATE", "pool_runners")
			},
			mended: func(t *testing.T, f *failedLaunch) {
				t.Helper()
				if err := allowWrites(f.db, "pool_runners"); err != nil {
					t.Fatalf("let the claim through: %v", err)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFailedLaunch(t, true, tc.broken)
			f.l.retryCleanup(t.Context())
			f.stillHeld(t, "after another try failed")

			if len(f.runner.destroyed) != 0 || len(f.registry.names) != 0 {
				t.Fatalf("destroyed %v and removed %v before the ledger answered",
					f.runner.destroyed, f.registry.names)
			}

			tc.mended(t, f)
			f.l.retryCleanup(t.Context())

			if !slices.Equal(f.registry.names, []string{f.runner.name}) ||
				!slices.Equal(f.runner.destroyed, []int64{failedLaunchRequest}) {
				t.Errorf("removed %v and destroyed %v, want the registered runner %q and its request",
					f.registry.names, f.runner.destroyed, f.runner.name)
			}
			f.settled(t)
			f.outcomes(t, alloc.PhaseFailed)
		})
	}
}

// A RELEASE THAT DOES NOT LAND after the answer is only a release from there on: the request is
// given up, nothing is asked or destroyed, and the release alone is tried again.
func TestAFailedLaunchsReleaseThatDoesNotLandIsTriedAgain(t *testing.T) {
	t.Parallel()

	for name, completed := range map[string]bool{"no completion": false, "a completion arrived": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFailedLaunch(t, false, (*failedLaunch).unread)
			if completed {
				f.completes(t, "", "Canceled")
			}
			f.readable(t)
			if err := refuseWrites(f.db, "UPDATE OF phase", "leases"); err != nil {
				t.Fatalf("refuse the release: %v", err)
			}
			f.l.retryCleanup(t.Context())
			f.l.attempts.Wait()

			f.l.mu.Lock()
			held, entry := f.l.running[failedLaunchRequest], underNumber(f.l, failedLaunchRequest)
			f.l.mu.Unlock()
			if held != nil {
				t.Error("a launch proved to have started nothing is still counted as running")
			}
			// NO LONGER A QUESTION, or a stop would leave the release it owes to the lease's expiry.
			if entry == nil || !entry.releaseOnly || entry.launchUnsettled {
				t.Fatalf("the release that did not land is not owed as one: %+v", entry)
			}
			if completed && f.completion(t).Retired {
				t.Error("the completion was retired before the room it ends was given back")
			}

			if err := allowWrites(f.db, "leases"); err != nil {
				t.Fatalf("let the release through: %v", err)
			}
			f.l.retryCleanup(t.Context())
			f.l.attempts.Wait()
			if len(f.bound) != 0 || len(f.runner.destroyed) != 0 || len(f.registry.names) != 0 {
				t.Errorf("destroyed %v and %v and removed %v for a launch that started nothing",
					f.bound, f.runner.destroyed, f.registry.names)
			}
			f.settled(t)
			f.outcomes(t, alloc.PhaseFailed)
			if completed && !f.completion(t).Retired {
				t.Error("the completion is still owed once its room was given back")
			}
		})
	}
}

// ONLY PROOF GIVES THE ROOM BACK: a registered runner whose removal GitHub refuses keeps it.
func TestAFailedLaunchsRunnerThatCannotBeRetiredKeepsItsRoom(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.registry.err = errors.New("GitHub is unreachable")
	f.readable(t)
	f.l.retryCleanup(t.Context())

	if _, err := f.a.Lease(t.Context(), f.lease.ID); err != nil {
		t.Fatalf("the room was given back with its runner still registered: %v", err)
	}
	if len(f.runner.destroyed) != 0 {
		t.Errorf("destroyed %v before the registration was withdrawn", f.runner.destroyed)
	}

	// THE POOL'S JOURNAL HAS IT NOW, which skips a member the cleanup set still names.
	f.l.backgroundLaunches = true
	members, err := f.a.PoolRunners(t.Context(), f.l.tier)
	if err != nil || len(members) != 1 || members[0].Status != alloc.PoolRunnerRetiring {
		t.Fatalf("the pool's journal = %+v, %v, want the runner retiring", members, err)
	}

	f.registry.err = nil
	if err := f.l.reconcilePool(t.Context(), 0); err != nil {
		t.Fatalf("reconcilePool: %v", err)
	}
	f.settled(t)
}

// GITHUB CAN END the job while the question is open, and that completion is settled too.
func TestACompletionThatFindsAFailedLaunchUnsettledIsSettledWithIt(t *testing.T) {
	t.Parallel()

	for name, registered := range map[string]bool{"registered": true, "not registered": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFailedLaunch(t, registered, (*failedLaunch).unread)
			f.completes(t, "", "Canceled")

			// THE LEDGER STILL CANNOT ANSWER, which releases nothing and settles no completion.
			f.settle(t)
			f.stillHeld(t, "after a completion the ledger could not answer for")
			if f.completion(t).Retired {
				t.Fatal("the completion was settled on a question nobody had answered")
			}

			f.readable(t)
			f.settle(t)
			// ONLY A RUNNER THAT REGISTERED CAN HAVE RUN THE JOB, and only its machine is asked for.
			want, asked := alloc.PhaseFailed, 0
			if registered {
				want, asked = alloc.PhaseDone, 1
			}
			if len(f.bound) != asked || len(f.runner.destroyed) != 0 {
				t.Errorf("asked %v of the holder and %v by request alone, want %d", f.bound, f.runner.destroyed, asked)
			}

			f.settled(t)
			f.outcomes(t, want)
			// RETIRED, NOT GONE, until its message is acknowledged.
			if got := f.completion(t); !got.Retired {
				t.Errorf("the completion on record = %+v, want it retired", got)
			}
		})
	}
}

// THE JOB OF A RUNNER THE LAUNCH DID START can end before the question is answered. Its completion
// ends the runner as any other's does, archived as a job that ran, and is asked of the node the ledger
// names: that node away, nobody else's silence says the machine is gone.
func TestACompletionOfAFailedLaunchsRunningJobEndsIt(t *testing.T) {
	t.Parallel()

	for name, heard := range map[string]bool{"its start was recorded": true, "its start was never heard of": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFailedLaunch(t, true, (*failedLaunch).unread)
			f.readable(t)
			f.holder = dispatch.ErrHolderUnavailable
			if heard {
				f.started(t, failedLaunchRequest, "job-11")
			}
			f.completes(t, "job-11", "Succeeded")
			f.settle(t)

			if _, err := f.a.Lease(t.Context(), f.lease.ID); err != nil {
				t.Fatalf("the room was given back while the node that holds the machine was away: %v", err)
			}
			want := holderAsk(failedLaunchRequest, f.lease.ID, f.node, f.lease.Epoch, alloc.PhaseDone, "Succeeded")
			if len(f.bound) == 0 || f.bound[0] != want || len(f.runner.destroyed) != 0 {
				t.Errorf("asked %v of the holder and %v by request alone, want %q", f.bound, f.runner.destroyed, want)
			}
			// THE NODE'S WORD THAT NOTHING RAN is taken back by a job that did.
			if len(f.l.gone) != 0 {
				t.Errorf("the machine of a job that ran is still taken for gone: %v", f.l.gone)
			}

			f.holder = nil
			f.settle(t)
			f.settled(t)
			f.outcomes(t, alloc.PhaseDone)
			// WHAT A RESTART WOULD RELEASE IT AS, recorded before the release is tried.
			if got := f.completion(t); got.Outcome != string(alloc.PhaseDone) || got.LeaseNode != f.node {
				t.Errorf("the completion is recorded as %q on %q, want done on %q", got.Outcome, got.LeaseNode, f.node)
			}
		})
	}
}

// WHAT A RESTART WOULD DESTROY BY is recorded with the completion: the lease the listener holds now,
// not the copy the question was parked with, which names no node.
func TestACompletionIsRecordedWithTheLeaseHeldNow(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.readable(t)

	binding, err := f.a.PoolRunnerByLease(t.Context(), f.lease.ID)
	if err != nil {
		t.Fatal(err)
	}
	// AS A COMPLETION THAT NAMES ITS RUNNER HAS IT READ AGAIN.
	if err := f.l.restorePoolLease(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	f.completes(t, "job-11", "Succeeded")

	if got := f.completion(t); got.LeaseNode != f.node || got.Outcome != string(alloc.PhaseDone) {
		t.Errorf("the completion is recorded on node %q as %q, want %q as done", got.LeaseNode, got.Outcome, f.node)
	}
}

// A LEDGER OUTAGE LONGER THAN A LEASE has the listener drop it. Once the runner turns out to be busy
// its lease is renewed here again, or nobody would, except one in quarantine, whose end is its host's
// to prove and which a renewal would put off for ever.
func TestAFailedLaunchsBusyRunnerIsRenewedAgain(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		quarantined, githubAlone bool
	}{
		"the ledger knows its job": {},
		"only GitHub knows":        {githubAlone: true},
		"it was quarantined":       {quarantined: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFailedLaunch(t, true, (*failedLaunch).unread)
			f.l.mu.Lock()
			delete(f.l.running, failedLaunchRequest)
			f.l.mu.Unlock()
			f.readable(t)

			if tc.githubAlone {
				f.registry.busy = map[string]bool{f.runner.name: true}
			} else {
				f.started(t, 12, "job-12")
			}
			if tc.quarantined {
				f.now = f.now.Add(24 * time.Hour)
				if _, err := f.a.Reap(t.Context()); err != nil {
					t.Fatal(err)
				}
			}

			// THE LEASE CANNOT BE READ YET, so the question stays open.
			if err := f.exec(`ALTER TABLE leases RENAME TO leases_away`); err != nil {
				t.Fatal(err)
			}
			f.settle(t)
			if entry := underNumber(f.l, failedLaunchRequest); entry == nil || !entry.launchUnsettled {
				t.Fatalf("the question was closed before anyone renewed the lease: %+v", entry)
			}
			if err := f.exec(`ALTER TABLE leases_away RENAME TO leases`); err != nil {
				t.Fatal(err)
			}
			f.settle(t)

			lease := f.l.running[failedLaunchRequest]
			if tc.quarantined {
				if lease != nil {
					t.Errorf("a quarantined lease is renewed: %+v", lease)
				}
			} else if lease == nil || lease.ID != f.lease.ID || lease.Node != f.node {
				t.Errorf("the lease renewed here is %+v, want the ledger's %s on %s", lease, f.lease.ID, f.node)
			}
			if entry := underNumber(f.l, failedLaunchRequest); entry != nil {
				t.Errorf("the question is still open: %+v", entry)
			}
			if _, err := f.a.Lease(t.Context(), f.lease.ID); err != nil {
				t.Errorf("the room was given back under a running job: %v", err)
			}
		})
	}
}

// A JOB THAT STARTS BETWEEN THE READ AND THE CLAIM keeps its runner: a retiring one's node is told to
// end it.
func TestAFailedLaunchsRunnerIsNotClaimedOnceItsJobStarts(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.readable(t)

	// THE START IS WRITTEN AND NOT COMMITTED while the question is read, and the claim waits for it.
	// Repeated until the read did come first, which a claim that was made and refused proves.
	for range 20 {
		if err := f.exec(`UPDATE pool_runners SET status = 'idle', job_id = ''`); err != nil {
			t.Fatal(err)
		}

		refused := &refusedWrites{}
		f.db.Observe(refused)
		status, err := "", error(nil)
		done := make(chan struct{})
		if txErr := f.db.Tx(t.Context(), func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(t.Context(),
				`UPDATE pool_runners SET status = 'busy', job_id = 'job-12'`); err != nil {
				return err
			}
			go func() {
				defer close(done)

				var member alloc.PoolRunner
				member, err = f.l.claimFailedLaunch(t.Context(), f.lease.ID)
				status = member.Status
			}()
			time.Sleep(300 * time.Millisecond)

			return nil
		}); txErr != nil {
			t.Fatal(txErr)
		}
		<-done

		if err != nil || status != alloc.PoolRunnerBusy {
			t.Fatalf("the claim answered %q, %v, want %q", status, err, alloc.PoolRunnerBusy)
		}
		if member, err := f.a.PoolRunnerByLease(t.Context(), f.lease.ID); err != nil ||
			member.Status != alloc.PoolRunnerBusy {
			t.Fatalf("the runner is %q, %v, want it left %q", member.Status, err, alloc.PoolRunnerBusy)
		}
		if refused.n.Load() > 0 {
			return
		}
	}

	t.Fatal("no claim was ever made against a job that had started, so this proves nothing")
}

// refusedWrites counts the ledger's writes that were rolled back.
type refusedWrites struct{ n atomic.Int32 }

func (*refusedWrites) WriteWaited(time.Duration) {}
func (*refusedWrites) WriteRetried()             {}
func (r *refusedWrites) WriteHeld(_ time.Duration, committed bool) {
	if !committed {
		r.n.Add(1)
	}
}

// GITHUB'S WORD THAT A RUNNER IS BUSY takes back the node's that its machine is gone, though the
// ledger could not write it down.
func TestABusyRunnersMachineIsNoLongerTakenForGone(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.readable(t)
	f.registry.busy = map[string]bool{f.runner.name: true}

	member, err := f.l.claimFailedLaunch(t.Context(), f.lease.ID)
	if err != nil || !f.l.isProvedGone(f.lease.ID) {
		t.Fatalf("claimed %+v, %v, gone %v, want it claimed and taken for gone", member, err, f.l.gone)
	}
	if err := refuseWrites(f.db, "UPDATE", "pool_runners"); err != nil {
		t.Fatal(err)
	}
	member.Status = alloc.PoolRunnerRetiring
	f.l.retireMember(t.Context(), member, alloc.PhaseFailed)

	if f.l.isProvedGone(f.lease.ID) {
		t.Error("the machine of a runner GitHub says is busy is still taken for gone")
	}
}

// A STOP LEAVES IT TO THE NEXT PROCESS, which never renews a lease it does not know, so the room
// stays charged for its host to answer, and never comes back by a guess at the stop.
func TestAFailedLaunchStillUnsettledAtAStopIsLeftToTheNextStart(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, false, (*failedLaunch).unread)

	// THE LEDGER ANSWERS AGAIN BY THE STOP, so only the rule keeps its hands off.
	f.readable(t)
	f.l.seal()
	destroyed := f.l.destroyAll(t.Context(), false, nil)
	f.l.releaseAll(t.Context(), destroyed)

	if len(f.runner.destroyed) != 0 || len(f.bound) != 0 {
		t.Errorf("the stop destroyed %v and %v on a question nobody had answered", f.runner.destroyed, f.bound)
	}
	if _, err := f.a.Lease(t.Context(), f.lease.ID); err != nil {
		t.Fatalf("the stop gave the room back on a question nobody had answered: %v", err)
	}

	f.now = f.now.Add(24 * time.Hour)
	if _, err := f.a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}

	if lease, err := f.a.Lease(t.Context(), f.lease.ID); err != nil || lease.Phase != alloc.PhaseQuarantine {
		t.Errorf("the lease is %+v, %v, want quarantined until its host answers", lease, err)
	}
}

// A RUNNER THAT PICKED UP A JOB WHILE THE QUESTION WAS OPEN KEEPS ITS MACHINE, whether the ledger
// has heard of that job or GitHub alone has.
func TestAFailedLaunchsRunnerThatIsRunningAJobKeepsItsMachine(t *testing.T) {
	t.Parallel()

	for name, heard := range map[string]bool{"the ledger knows its job": true, "only GitHub knows": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFailedLaunch(t, true, (*failedLaunch).unread)
			f.registry.busy = map[string]bool{f.runner.name: true}
			f.readable(t)

			if heard {
				f.started(t, 12, "job-12")
			}

			f.settle(t)

			if len(f.runner.destroyed) != 0 || len(f.bound) != 0 {
				t.Errorf("destroyed %v under a running job", f.runner.destroyed)
			}
			if heard && len(f.registry.names) != 0 {
				t.Errorf("asked GitHub to remove %v, which the ledger says is running a job", f.registry.names)
			}
			if _, err := f.a.Lease(t.Context(), f.lease.ID); err != nil {
				t.Errorf("the room was given back under a running job: %v", err)
			}

			member, err := f.a.PoolRunnerByLease(t.Context(), f.lease.ID)
			if err != nil || member.Status != alloc.PoolRunnerBusy {
				t.Errorf("the runner is on record as %+v, %v, want busy, so its completion ends it", member, err)
			}

			f.l.mu.Lock()
			defer f.l.mu.Unlock()

			if f.l.running[failedLaunchRequest] == nil {
				t.Error("nothing renews the lease of a running job")
			}
			if entry := underNumber(f.l, failedLaunchRequest); entry != nil {
				t.Errorf("a cleanup is still owed for a running job: %+v", entry)
			}
			// OR ITS END WOULD NOT BE ASKED OF THE NODE THAT HOLDS IT, nor owed once its lease is lost.
			if len(f.l.gone) != 0 {
				t.Errorf("a running job's machine is still taken for gone: %v", f.l.gone)
			}
		})
	}
}

// WHAT IS ALREADY OWED FOR THE REQUEST IS KEPT when its launch fails and is parked over it, and the
// lease the question is about is added to it.
func TestAFailedLaunchParkedOverAnOwedCleanupKeepsBoth(t *testing.T) {
	t.Parallel()

	for name, completed := range map[string]bool{"a destroy": false, "a completion": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFailedLaunch(t, false, func(f *failedLaunch) error {
				if completed {
					f.completes(t, "", "Canceled")
				} else {
					f.l.mu.Lock()
					keepAll(f.l, map[int64]*pendingCleanup{failedLaunchRequest: {
						job: dispatch.Job{RequestID: failedLaunchRequest}}})
					f.l.mu.Unlock()
				}

				return f.unread()
			})

			f.readable(t)
			f.settle(t)

			f.settled(t)
			f.outcomes(t, alloc.PhaseFailed)

			if completed && !f.completion(t).Retired {
				t.Error("the completion that was already owed is lost")
			}
		})
	}
}

// A COMPLETION THAT CAME AFTER THE ATTEMPT WAS LISTED is asked about as one: the listed job carries no
// result, and settled as it stands would destroy and release on an unanswered question.
func TestAnAttemptListedBeforeItsCompletionStillAsks(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.readable(t)
	f.completes(t, "job-11", "Succeeded")

	f.l.attempt(t.Context(), workNumbered(f.l, failedLaunchRequest))

	want := holderAsk(failedLaunchRequest, f.lease.ID, f.node, f.lease.Epoch, alloc.PhaseDone, "Succeeded")
	if !slices.Equal(f.bound, []string{want}) || len(f.runner.destroyed) != 0 {
		t.Errorf("asked %v of the holder and %v by request alone, want %q", f.bound, f.runner.destroyed, want)
	}
}

// completingRegistry has GitHub's completion arrive while a removal is asked.
type completingRegistry struct{ then func() }

func (r *completingRegistry) RemoveRunner(context.Context, int64, string) (int64, error) {
	if then := r.then; then != nil {
		r.then = nil
		then()
	}

	return 0, nil
}

func TestACompletionThatArrivesDuringTheQuestionIsSettled(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.readable(t)
	f.l.registry = &completingRegistry{then: func() { f.completes(t, "", "Canceled") }}
	f.settle(t)

	f.settled(t)
	f.outcomes(t, alloc.PhaseDone)
	if !f.completion(t).Retired {
		t.Error("the completion that arrived during the question is still owed")
	}
}

// THE JOB IT WAS BOUGHT FOR WAS CANCELLED, and its runner ends as an idle one does: only once GitHub
// says it runs no other job. The pool finishes a retirement GitHub did not answer, and archives it as it
// does every idle member's.
func TestACancelledFailedLaunchsRunnerWaitsForGitHub(t *testing.T) {
	t.Parallel()

	for name, busy := range map[string]bool{"GitHub cannot be asked": false, "GitHub says it is busy": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFailedLaunch(t, true, (*failedLaunch).unread)
			f.readable(t)
			if busy {
				f.registry.busy = map[string]bool{f.runner.name: true}
			} else {
				f.registry.err = errors.New("GitHub is unreachable")
			}
			f.delivers(t, dispatch.Job{RequestID: failedLaunchRequest, RunID: 101, JobID: "job-11", Result: "Canceled"})
			f.settle(t)

			if _, err := f.a.Lease(t.Context(), f.lease.ID); err != nil {
				t.Fatalf("the room was given back before GitHub said the runner is free: %v", err)
			}
			if len(f.bound) != 0 || len(f.runner.destroyed) != 0 {
				t.Fatalf("destroyed %v and %v before GitHub said the runner is free", f.bound, f.runner.destroyed)
			}

			f.registry.busy, f.registry.err = nil, nil
			if busy {
				// IT RAN ANOTHER JOB, whose completion names it and is the one that ends it.
				f.delivers(t, dispatch.Job{RequestID: 12, RunID: 102, JobID: "job-12", RunnerID: 91,
					RunnerName: f.runner.name, Result: "Succeeded"})
			} else if err := f.l.handle(t.Context(), &Message{MessageID: 6, Statistics: &Statistics{}}); err != nil {
				t.Fatalf("the pool's next pass: %v", err)
			}
			f.settle(t)
			f.settled(t)
			f.outcomes(t, alloc.PhaseDone)
			if pending, err := f.db.PendingCompletions(t.Context(), f.l.tier); err != nil ||
				slices.ContainsFunc(pending, func(row state.PendingCompletion) bool { return row.JobID == "job-11" }) {
				t.Errorf("a cancellation that named no runner is on record: %+v, %v", pending, err)
			}
		})
	}
}

// A LEASE THIS LISTENER DROPPED is still named on the completion's record, or a restart would have
// nothing to release.
func TestACompletionAfterTheLeaseWasDroppedStillNamesIt(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.l.mu.Lock()
	delete(f.l.running, failedLaunchRequest)
	f.l.mu.Unlock()
	f.completes(t, "job-11", "Succeeded")

	if got := f.completion(t); got.LeaseID != f.lease.ID || got.LeaseNode != f.node {
		t.Errorf("the completion is recorded for lease %q on %q, want %q on %q", got.LeaseID, got.LeaseNode,
			f.lease.ID, f.node)
	}
}

// A LEASE THAT IS OVER HAS NO MACHINE, though its runner's row is left: nothing is asked by a request
// that may have been given out again.
func TestACompletionOfAFailedLaunchWhoseLeaseIsOverDestroysNothing(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.readable(t)
	f.started(t, failedLaunchRequest, "job-11")
	if err := f.a.Release(t.Context(), f.lease.ID, f.lease.Epoch, alloc.PhaseDone); err != nil {
		t.Fatal(err)
	}
	f.completes(t, "job-11", "Succeeded")
	f.settle(t)

	if len(f.bound) != 0 || len(f.runner.destroyed) != 0 {
		t.Errorf("destroyed %v and %v for a lease that is over", f.bound, f.runner.destroyed)
	}
	f.settled(t)
	if !f.completion(t).Retired {
		t.Error("the completion is still owed")
	}
}

// AN ANSWER THAT NOTHING WAS REGISTERED settles no runner, though one is on record for the same request:
// it is another lease's, and marked retired its node would be told to end it.
func TestAnAnsweredFailedLaunchLeavesAnotherLeasesRunnerAlone(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, false, (*failedLaunch).unread)
	f.readable(t)

	// ITS LEASE IS OVER and its row is kept, as after a completion GitHub has not acknowledged.
	const other = "another-lease"
	if err := f.a.RegisterPoolRunner(t.Context(), alloc.PoolRunner{LeaseID: other, Tier: f.l.tier,
		LaunchRequestID: failedLaunchRequest, RunnerName: "another"}); err != nil {
		t.Fatalf("RegisterPoolRunner: %v", err)
	}
	f.settle(t)

	f.settled(t)
	if got, err := f.a.PoolRunnerByLease(t.Context(), other); err != nil || got.Status != alloc.PoolRunnerIdle {
		t.Errorf("another lease's runner is %q, %v, want it untouched", got.Status, err)
	}
}

func TestOnlyAListenersOwnPhasesAreRenewedHere(t *testing.T) {
	t.Parallel()

	for phase, want := range map[alloc.Phase]bool{
		alloc.PhaseAssigned: true, alloc.PhaseLaunching: true, alloc.PhaseOnline: true, alloc.PhaseBusy: true,
		alloc.PhaseCustody: false, alloc.PhaseTeardown: false, alloc.PhaseQuarantine: false,
		alloc.PhaseDone: false, alloc.PhaseFailed: false,
	} {
		if got := renewableHere(phase); got != want {
			t.Errorf("a lease in %s is renewed here: %v, want %v", phase, got, want)
		}
	}
}

// A QUESTION THE LEDGER GOES ON NOT ANSWERING is asked less and less often.
func TestAnUnansweredFailedLaunchBacksOff(t *testing.T) {
	t.Parallel()

	for name, completed := range map[string]bool{"the question": false, "its completion": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFailedLaunch(t, false, (*failedLaunch).unread)
			f.l.retryFirst, f.l.retryMax = time.Hour, 4*time.Hour
			if completed {
				f.completes(t, "", "Canceled")
			}

			for _, want := range []time.Duration{time.Hour, 2 * time.Hour, 4 * time.Hour, 4 * time.Hour} {
				id := workNumbered(f.l, failedLaunchRequest)
				if entry := f.l.work(id); entry != nil {
					entry.at = time.Time{}
				}
				f.l.attempt(t.Context(), id)
				f.l.endAttempt(id, time.Time{})
				if entry := underNumber(f.l, failedLaunchRequest); entry == nil || entry.wait != want {
					t.Fatalf("the next question waits as %+v, want %s", entry, want)
				}
			}
		})
	}
}

func TestAFailedLaunchIsArchivedByWhetherAJobStarted(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		member alloc.PoolRunner
		want   alloc.Phase
	}{
		"nothing":      {alloc.PoolRunner{Status: alloc.PoolRunnerRetiring}, alloc.PhaseFailed},
		"a request":    {alloc.PoolRunner{Status: alloc.PoolRunnerRetiring, ActualRequestID: 1}, alloc.PhaseDone},
		"a run":        {alloc.PoolRunner{Status: alloc.PoolRunnerRetiring, RunID: 1}, alloc.PhaseDone},
		"a job":        {alloc.PoolRunner{Status: alloc.PoolRunnerRetiring, JobID: "job"}, alloc.PhaseDone},
		"GitHub alone": {alloc.PoolRunner{Status: alloc.PoolRunnerBusy}, alloc.PhaseDone},
	} {
		if got := failedLaunchOutcome(tc.member); got != tc.want {
			t.Errorf("%s: archived as %s, want %s", name, got, tc.want)
		}
	}
}

// A LATER DELIVERY FOR THE REQUEST KEEPS THE OBLIGATION from an attempt that had taken up an earlier
// one, whose settlement the ledger refuses for ever.
func TestAnEarlierCompletionDoesNotTakeAFailedLaunchBack(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, false, (*failedLaunch).unread)
	f.readable(t)
	f.completes(t, "", "Canceled")

	f.l.mu.Lock()
	earlier := underNumber(f.l, failedLaunchRequest).job
	f.l.mu.Unlock()

	later := earlier
	later.CompletionID++
	if _, err := f.l.recordCompletion(t.Context(), later); err != nil {
		t.Fatal(err)
	}
	if !f.l.parkCompletion(t.Context(), later) {
		t.Fatal("the later completion was not parked")
	}

	f.l.complete(t.Context(), earlier)
	f.settle(t)
	f.settled(t)
	if !f.completion(t).Retired {
		t.Error("the later completion is still owed")
	}
}

// WHAT A LOST LEASE LEFT OWED knew nothing of the launch: its question is asked all the same, and the
// job it was bought for is named.
func TestAFailedLaunchParkedOverALostLeasesEntryIsAsked(t *testing.T) {
	t.Parallel()

	for name, entry := range map[string]pendingCleanup{
		"a row to retire":  {retireOnly: true},
		"a release":        {releaseOnly: true},
		"a destroy of old": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			released, past := entry.releaseOnly, entry.releaseOnly || entry.retireOnly
			f := newFailedLaunch(t, false, func(f *failedLaunch) error {
				entry.job = dispatch.Job{RequestID: failedLaunchRequest}
				f.l.mu.Lock()
				keepAll(f.l, map[int64]*pendingCleanup{failedLaunchRequest: &entry})
				f.l.mu.Unlock()

				return f.unread()
			})
			f.settle(t)
			f.stillHeld(t, "while the ledger does not answer")
			// AN ATTEMPT INSIDE THE OLD ENTRY ends by deleting it, and must not take the question along.
			f.readable(t)
			switch {
			case released:
				f.l.settledRelease(t.Context(), workID(f.lease.ID), &entry)
			case past:
				f.l.retireParked(t.Context(), workID(f.lease.ID), &entry, entry.job)
			}
			if own := underNumber(f.l, failedLaunchRequest); past && (own == nil || own == &entry || !own.launchUnsettled) {
				t.Fatalf("the question is %+v, want it asked in an entry of its own", own)
			}
			f.settle(t)
			f.settled(t)

			var job string
			if err := f.db.View(t.Context(), func(tx state.Querier) error {
				return tx.QueryRowContext(t.Context(),
					`SELECT github_job_id FROM job_history WHERE lease_id = $1`, f.lease.ID).Scan(&job)
			}); err != nil || job != "job-11" {
				t.Errorf("the failure names job %q, %v, want job-11", job, err)
			}
		})
	}
}

// losingRegistry has the lease dropped while the removal is asked, which then fails.
type losingRegistry struct{ f *failedLaunch }

func (r *losingRegistry) RemoveRunner(context.Context, int64, string) (int64, error) {
	r.f.l.mu.Lock()
	delete(r.f.l.running, failedLaunchRequest)
	r.f.l.mu.Unlock()

	return 0, errors.New("GitHub is unreachable")
}

// A LEASE LOST DURING THE RETIREMENT keeps the question open, since GitHub can still say its runner is
// busy and the pool's journal renews nothing.
func TestAFailedLaunchsLeaseLostDuringItsRetirementIsRenewedOnceBusy(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.readable(t)
	f.l.registry = &losingRegistry{f: f}
	f.settle(t)
	if entry := underNumber(f.l, failedLaunchRequest); entry == nil || !entry.launchUnsettled {
		t.Fatalf("the question was closed with nobody renewing the lease: %+v", entry)
	}

	f.registry.busy = map[string]bool{f.runner.name: true}
	f.l.registry = f.registry
	// AS THE CAPACITY PASS LISTS A LEASE NOBODY HERE RENEWS.
	f.l.adopted = map[string]bool{f.lease.ID: true}
	f.settle(t)

	if lease := f.l.running[failedLaunchRequest]; lease == nil || lease.ID != f.lease.ID {
		t.Errorf("the lease renewed here is %+v, want %s", lease, f.lease.ID)
	}
	if len(f.l.adopted) != 0 {
		t.Errorf("the lease is counted twice: %v", f.l.adopted)
	}
}

// ON THE FIRST TRY TOO: a launch reported as failed whose runner already has a job, with the ledger
// answering, is asked of nobody and ended by nobody.
func TestAFailedLaunchAlreadyBusyIsKeptAtOnce(t *testing.T) {
	t.Parallel()

	only := tier("billet-4vcpu-a")
	a := newAllocator(t, alloc.Limits{MaxVCPU: 4, MaxMemory: 16 * config.GiB}, []config.Tier{only})
	registry := &fakeRunnerRegistry{}
	runner := &busyFailure{journaledFailureRunner{allocator: a}}
	l := NewListener(a, only.Label, &fakeSession{}, WithRunnerRegistry(registry), WithRunner(runner))
	lease := holdRunning(t, l, a, only.Label, 7)

	if err := l.launch(t.Context(), lease, dispatch.Job{RequestID: 7}); err != nil {
		t.Fatal(err)
	}

	if len(registry.names) != 0 || len(runner.destroyed) != 0 {
		t.Errorf("removed %v and destroyed %v under a running job", registry.names, runner.destroyed)
	}
	if l.running[7] == nil || underNumber(l, 7) != nil || len(l.gone) != 0 {
		t.Errorf("renewed %v, owed %+v, gone %v, want it renewed and nothing else", l.running[7], underNumber(l, 7), l.gone)
	}
	if member, err := a.PoolRunnerByLease(t.Context(), lease.ID); err != nil || member.Status != alloc.PoolRunnerBusy {
		t.Errorf("the runner is %q, %v, want busy", member.Status, err)
	}
}

// busyFailure fails a launch whose runner GitHub has already given a job.
type busyFailure struct{ journaledFailureRunner }

func (r *busyFailure) Launch(ctx context.Context, lease *alloc.Lease, job dispatch.Job) error {
	failed := r.journaledFailureRunner.Launch(ctx, lease, job)
	if _, err := r.allocator.StartPoolRunner(ctx, lease.ID, lease.Tier, 91, r.name, 8, 9, "job",
		alloc.JobIdentity{}); err != nil {
		return errors.Join(dispatch.ErrCustody, err)
	}

	return failed
}

// A COMPLETION THAT CARRIES ITS RUNNER'S OWN ID IS THAT RUNNER'S, name or not, and is asked of the node the
// ledger names, though no start was heard of.
func TestACompletionThatNamesNoRunnerNameStillAsksItsNode(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.readable(t)
	f.holder = dispatch.ErrHolderUnavailable
	f.l.backgroundLaunches = true
	f.delivers(t, dispatch.Job{RequestID: failedLaunchRequest, RunnerID: 91, Result: "Canceled"})
	f.settle(t)

	if _, err := f.a.Lease(t.Context(), f.lease.ID); err != nil {
		t.Fatalf("the room was given back with the node away: %v", err)
	}
	if len(f.bound) == 0 || len(f.runner.destroyed) != 0 {
		t.Errorf("asked %v of the holder and %v by request alone", f.bound, f.runner.destroyed)
	}
	if len(f.l.gone) != 0 {
		t.Errorf("the machine of a job that ran is still taken for gone: %v", f.l.gone)
	}

	f.holder = nil
	f.settle(t)
	f.settled(t)
	f.outcomes(t, alloc.PhaseDone)
}

// A JOB'S COMPLETION THAT ARRIVES WHILE ITS RUNNER IS BEING RETIRED takes back that nothing ran, so the
// machine is asked of the node that holds it and its room waits for that answer.
func TestACompletionDuringARetirementIsAskedOfItsNode(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.readable(t)
	f.holder = dispatch.ErrHolderUnavailable
	f.l.registry = &completingRegistry{then: func() { f.completes(t, "job-11", "Succeeded") }}
	// THE ONE ATTEMPT THE COMPLETION ARRIVES IN, before any that takes it up.
	f.l.attempt(t.Context(), workNumbered(f.l, failedLaunchRequest))

	// THE COMPLETION DESTROYS IT, with the result its caches are published by.
	if len(f.bound) != 0 || len(f.runner.destroyed) != 0 {
		t.Errorf("the retirement asked %v of the holder and %v by request alone, over the completion",
			f.bound, f.runner.destroyed)
	}

	f.settle(t)

	if _, err := f.a.Lease(t.Context(), f.lease.ID); err != nil {
		t.Fatalf("the room was given back with the node away: %v", err)
	}
	if len(f.bound) == 0 || len(f.runner.destroyed) != 0 {
		t.Errorf("asked %v of the holder and %v by request alone", f.bound, f.runner.destroyed)
	}

	f.holder = nil
	f.settle(t)
	f.settled(t)
}

// A REQUEST IS REFUSED until its runner's row is settled too, which is found by the request.
func TestARequestStaysRefusedUntilItsRunnersRowIsSettled(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, false, (*failedLaunch).unread)
	f.readable(t)
	f.completes(t, "", "Canceled")
	entry := underNumber(f.l, failedLaunchRequest)
	f.l.mu.Lock()
	entry.launchUnsettled, entry.releaseOnly, entry.registeredNone = false, true, true
	f.l.mu.Unlock()

	if handled, settled := f.l.releaseParked(t.Context(), workNumbered(f.l, failedLaunchRequest)); !handled || !settled {
		t.Fatalf("the release = %v, %v, want it settled", handled, settled)
	}
	if underNumber(f.l, failedLaunchRequest) != entry {
		t.Fatal("the request can be given another lease, whose runner this completion would mark retired")
	}

	f.l.settledRelease(t.Context(), workID(f.lease.ID), entry)
	f.l.mu.Lock()
	delete(f.l.running, failedLaunchRequest)
	f.l.mu.Unlock()
	f.l.forgetRetired(f.lease.ID)
	f.settled(t)
	if !f.completion(t).Retired {
		t.Error("the completion is still owed")
	}
}

// THE POOL'S JOURNAL CAN BE THE ONE GITHUB TELLS, with the lease lost meanwhile. NOTHING TAKES THE LEASE
// BACK, since what was read before GitHub answered can be fenced by then: it expires into quarantine,
// charged, with nothing here that would end its machine, and the job's completion settles it.
func TestABusyRunnersLeaseLostAfterItsQuestionIsLeftToItsCompletion(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.readable(t)
	f.registry.err = errors.New("GitHub is unreachable")
	f.settle(t)
	if entry := underNumber(f.l, failedLaunchRequest); entry != nil {
		t.Fatalf("the pool's journal does not have it yet: %+v", entry)
	}
	delete(f.l.running, failedLaunchRequest)

	f.registry.err, f.registry.busy = nil, map[string]bool{f.runner.name: true}
	member, err := f.a.PoolRunnerByLease(t.Context(), f.lease.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.l.retirePoolMember(t.Context(), member)

	f.now = f.now.Add(24 * time.Hour)
	if _, err := f.a.Reap(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.l.heartbeatPass(t.Context())
	f.settle(t)

	if f.l.running[failedLaunchRequest] != nil || underNumber(f.l, failedLaunchRequest) != nil {
		t.Errorf("renewed %+v and owed %+v, want the lease left alone", f.l.running[failedLaunchRequest],
			underNumber(f.l, failedLaunchRequest))
	}
	if lease, err := f.a.Lease(t.Context(), f.lease.ID); err != nil || lease.Phase != alloc.PhaseQuarantine {
		t.Fatalf("the lease is %+v, %v, want it quarantined and charged", lease, err)
	}
	if len(f.bound) != 0 || len(f.runner.destroyed) != 0 {
		t.Fatalf("asked %v and %v under a running job", f.bound, f.runner.destroyed)
	}

	// ITS COMPLETION, resolved to the runner it names as a message's is.
	f.registry.busy = nil
	member, err = f.a.PoolRunnerByLease(t.Context(), f.lease.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.l.restorePoolLease(t.Context(), member); err != nil {
		t.Fatal(err)
	}
	f.completes(t, "job-11", "Succeeded")
	f.settle(t)
	f.settled(t)
	if len(f.bound) != 1 {
		t.Errorf("asked %v of the node that holds the machine, want it asked once", f.bound)
	}
}

// ONE IN CUSTODY IS ITS NODE'S TO RENEW, and only its node's.
func TestABusyFailedLaunchInCustodyIsNotRenewedHere(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.readable(t)
	f.started(t, 12, "job-12")
	if err := f.exec(`UPDATE leases SET phase = 'custody'`); err != nil {
		t.Fatal(err)
	}
	f.settle(t)

	if lease := f.l.running[failedLaunchRequest]; lease != nil {
		t.Errorf("a lease its node renews is renewed here too: %+v", lease)
	}
	if entry := underNumber(f.l, failedLaunchRequest); entry != nil {
		t.Errorf("the question is still open: %+v", entry)
	}
}

// A LATER DELIVERY THAT CAME WHILE A DESTROY WAS OUT keeps the obligation when that destroy fails.
func TestAFailedDestroyLeavesALaterDeliverysObligation(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.readable(t)
	f.completes(t, "job-11", "Succeeded")
	f.holder = errors.New("the node is busy")
	f.asked = func() {
		f.asked = nil
		later := underNumber(f.l, failedLaunchRequest).job
		later.CompletionID++
		if got, err := f.l.recordCompletion(t.Context(), later); err != nil || got != state.PendingCompletionActionable {
			t.Errorf("the later delivery is answered %v, %v", got, err)
		}
		f.l.parkCompletion(t.Context(), later)
	}
	f.settle(t)
	if entry := underNumber(f.l, failedLaunchRequest); entry == nil || entry.job.Result != "Succeeded" {
		t.Fatalf("the obligation is %+v, want it still owed", entry)
	}

	f.holder = nil
	f.settle(t)
	f.settled(t)
}

// A DESTROY A LOST LEASE LEFT OWED can end after the launch's question is parked over it, and ends as
// one of a request it holds nothing for: neither way it settles takes the question with it.
func TestAnOlderAttemptsEndLeavesAFailedLaunchsQuestion(t *testing.T) {
	t.Parallel()

	for name, end := range map[string]func(context.Context, *Listener, dispatch.Job){
		"settled": func(ctx context.Context, l *Listener, job dispatch.Job) {
			l.settleCompletion(ctx, workNumbered(l, job.RequestID), job)
		},
		"its row not written": func(_ context.Context, l *Listener, job dispatch.Job) {
			l.parkRetirement(workNumbered(l, job.RequestID), job)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFailedLaunch(t, true, (*failedLaunch).unread)
			end(t.Context(), f.l, dispatch.Job{RequestID: failedLaunchRequest})
			f.stillHeld(t, "after an older attempt ended")

			f.readable(t)
			f.settle(t)
			f.settled(t)
			if len(f.registry.names) == 0 {
				t.Error("the runner's registration was never withdrawn")
			}
		})
	}
}

// A LEASE THAT CANNOT BE READ is not one that is over, for a completion settling or being recorded.
func TestACompletionWaitsForAFailedLaunchsLeaseToBeRead(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.readable(t)
	f.completes(t, "job-11", "Succeeded")
	if err := f.exec(`ALTER TABLE leases RENAME TO leases_away`); err != nil {
		t.Fatal(err)
	}
	f.settle(t)

	later := underNumber(f.l, failedLaunchRequest).job
	later.CompletionID++
	if _, err := f.l.recordCompletion(t.Context(), later); err == nil {
		t.Error("a completion was recorded without the node its lease names")
	}
	if err := f.exec(`ALTER TABLE leases_away RENAME TO leases`); err != nil {
		t.Fatal(err)
	}
	if entry := underNumber(f.l, failedLaunchRequest); entry == nil || !entry.launchUnsettled {
		t.Fatalf("the question was closed on a lease nobody could read: %+v", entry)
	}

	f.settle(t)
	f.settled(t)
	if len(f.bound) != 1 {
		t.Errorf("asked %v of the node that holds the machine, want it asked once", f.bound)
	}
}

// A FORCE ENDS ONE STILL UNSETTLED, its lease renewed here or not.
func TestAForceReachesAFailedLaunchStillUnsettled(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, false, (*failedLaunch).unread)
	f.readable(t)
	delete(f.l.running, failedLaunchRequest)

	if done := f.l.destroyAll(t.Context(), true, map[workID]bool{workNumbered(f.l, failedLaunchRequest): true}); !anyGone(done) {
		t.Errorf("a force left it: %v", done)
	}
	if len(f.runner.destroyed)+len(f.bound) != 1 {
		t.Errorf("asked %v and %v, want one destroy", f.runner.destroyed, f.bound)
	}
}

// WHAT A RESTART ARCHIVES A COMPLETED LEASE AS is what was recorded with its completion: done for a job
// that ran, though the launch it was parked for failed.
func TestACompletionOfAFailedLaunchIsRecordedAsWhatBecameOfItsJob(t *testing.T) {
	t.Parallel()

	for _, result := range []string{"Succeeded", "canceled"} {
		t.Run(result, func(t *testing.T) {
			t.Parallel()

			f := newFailedLaunch(t, true, (*failedLaunch).unread)
			f.readable(t)
			delete(f.l.running, failedLaunchRequest)
			f.completes(t, "job-11", result)

			if got := f.completion(t).Outcome; got != string(alloc.PhaseDone) {
				t.Errorf("recorded as %q, want done", got)
			}

			restarted := NewListener(f.a, f.l.tier, &fakeSession{}, WithRunnerRegistry(f.registry),
				WithCleanupRetryPacing(0, 0), WithCompletionStore(f.db), WithRunner(f.l.runner))
			if err := restarted.restoreCompletions(t.Context()); err != nil {
				t.Fatal(err)
			}
			f.l = restarted
			f.settle(t)
			f.settled(t)
			f.outcomes(t, alloc.PhaseDone)
		})
	}
}

// A CANCELLED JOB THAT NAMES ITS RUNNER RAN ON IT, by its id or its name, so its completion ends the
// machine through the node that holds it, though no start was recorded.
func TestACancelledJobThatNamesTheFailedLaunchsRunnerRanOnIt(t *testing.T) {
	t.Parallel()

	for name, byID := range map[string]bool{"by its id": true, "by its name": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFailedLaunch(t, true, (*failedLaunch).unread)
			f.readable(t)
			f.l.backgroundLaunches = true

			job := dispatch.Job{RequestID: failedLaunchRequest, RunID: 101, JobID: "job-11", Result: "Canceled"}
			if byID {
				job.RunnerID = 91
			} else {
				job.RunnerName = f.runner.name
			}
			f.delivers(t, job)
			f.stillHeld(t, "after the completion was parked")
			f.settle(t)

			want := holderAsk(failedLaunchRequest, f.lease.ID, f.node, f.lease.Epoch, alloc.PhaseDone, "Canceled")
			if len(f.bound) == 0 || f.bound[0] != want || len(f.runner.destroyed) != 0 {
				t.Errorf("asked %v of the holder and %v by request alone, want %q", f.bound, f.runner.destroyed, want)
			}
			f.settled(t)
			f.outcomes(t, alloc.PhaseDone)
		})
	}
}

// custodyFirst answers a destroy by request with custody, and counts them.
type custodyFirst struct {
	*failingLaunch
	asked int
}

func (r *custodyFirst) Destroy(context.Context, int64) error {
	r.asked++

	return dispatch.ErrCustody
}

// NOTHING ASKS A NODE BY THE REQUEST ALONE WHILE ITS QUESTION IS OPEN, a completion that names no
// result included, which would end by the request without the lease's holder being asked. A node's
// custody would then settle the runner's row, and the question would read that none registered and
// give back the room of a machine its node still holds.
func TestAnOpenQuestionIsNeverCompletedByItsRequestAlone(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.l.backgroundLaunches = true

	failing, ok := f.l.runner.(*failingLaunch)
	if !ok {
		t.Fatalf("the runner is a %T", f.l.runner)
	}
	r := &custodyFirst{failingLaunch: failing}
	f.l.runner = r

	// THE LEDGER ANSWERS AGAIN BEFORE THE MESSAGE, which reads it, and nothing has asked it yet.
	f.readable(t)
	f.delivers(t, dispatch.Job{RequestID: failedLaunchRequest, RunID: 101, JobID: "job-11",
		RunnerName: f.runner.name})
	f.stillHeld(t, "after a completion with no result")

	if r.asked != 0 || len(f.bound) != 0 {
		t.Fatalf("%d destroys by the request and %v of the holder, with the question still open", r.asked, f.bound)
	}

	f.settle(t)

	if r.asked != 0 || len(f.bound) == 0 {
		t.Errorf("%d destroys by the request and %v of the holder, want the holder alone", r.asked, f.bound)
	}
	f.settled(t)
}

// delivers has GitHub's message of one completed job handled.
func (f *failedLaunch) delivers(t *testing.T, job dispatch.Job) {
	t.Helper()

	if err := f.l.handle(t.Context(), &Message{MessageID: 5, Completed: []dispatch.Job{job},
		Statistics: &Statistics{}}); err != nil {
		t.Fatalf("handle the completion: %v", err)
	}
}

// A COMPLETION THAT NAMES THE RUNNER IS BOUND TO THE NODE THE LEDGER NAMES from the moment it is
// recorded, never to the parked copy, which names none: a force or a restart acts on what is held
// here before the question is asked again.
func TestACompletionOfAnOpenQuestionIsBoundToItsHolder(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.l.backgroundLaunches = true
	f.readable(t)
	f.started(t, failedLaunchRequest, "job-11")
	f.delivers(t, dispatch.Job{RequestID: failedLaunchRequest, RunID: 101, JobID: "job-11",
		RunnerName: f.runner.name, Result: "Succeeded"})
	f.stillHeld(t, "after the completion was parked")

	if f.node == "" {
		t.Fatal("the launch was put on no node, so this proves nothing")
	}
	if got := f.completion(t); got.LeaseNode != f.node || got.Outcome != string(alloc.PhaseDone) {
		t.Errorf("recorded for node %q as %s, want %q as done", got.LeaseNode, got.Outcome, f.node)
	}

	lease, outcome, _ := f.l.completionRelease(workNumbered(f.l, failedLaunchRequest), failedLaunchRequest)
	if lease == nil || lease.Node != f.node || outcome != alloc.PhaseDone {
		t.Fatalf("held for a destroy: %+v as %s, want node %q as done", lease, outcome, f.node)
	}

	// THE FORCE, before the cleanup loop has asked again, with the holder out of reach.
	f.holder = dispatch.ErrHolderUnavailable
	f.l.seal()
	f.l.destroyAll(t.Context(), true, nil)

	want := holderAsk(failedLaunchRequest, f.lease.ID, f.node, f.lease.Epoch, alloc.PhaseDone, "Succeeded")
	if !slices.Equal(f.bound, []string{want}) || len(f.runner.destroyed) != 0 {
		t.Errorf("asked %v of the holder and %v by request alone, want %q", f.bound, f.runner.destroyed, want)
	}
	if _, err := f.a.Lease(t.Context(), f.lease.ID); err != nil {
		t.Errorf("the room was given back with its holder out of reach: %v", err)
	}
}

// A REQUEST IS FREE AS SOON AS ITS LAST OBLIGATION SETTLES, in the attempt that settled it: GitHub's
// next job under it is refused until then.
func TestASettledFailedLaunchFreesItsRequestInTheSameAttempt(t *testing.T) {
	t.Parallel()

	t.Run("by the loop", func(t *testing.T) {
		t.Parallel()

		f := newFailedLaunch(t, false, (*failedLaunch).unread)
		f.readable(t)
		f.completes(t, "", "Canceled")

		f.l.retryCleanup(t.Context())
		f.l.attempts.Wait()
		f.settled(t)
	})

	t.Run("by a completion", func(t *testing.T) {
		t.Parallel()

		f := newFailedLaunch(t, false, (*failedLaunch).unread)
		f.readable(t)

		job := dispatch.Job{RequestID: failedLaunchRequest, RunID: 101, Result: "Canceled", CompletionID: 5,
			RunnerName: provider.InstanceName(f.lease.ID)}
		if _, err := f.l.recordCompletion(t.Context(), job); err != nil {
			t.Fatalf("recordCompletion: %v", err)
		}

		// ITS RELEASE ALONE IS OWED.
		f.l.mu.Lock()
		delete(f.l.running, failedLaunchRequest)
		delete(f.l.gone, f.lease.ID)
		keepUnder(f.l, failedLaunchRequest, &pendingCleanup{job: job, lease: f.lease,
			outcome: alloc.PhaseFailed, releaseOnly: true})
		f.l.mu.Unlock()

		f.l.complete(t.Context(), job)
		f.settled(t)
	})
}

// A FAILED LAUNCH FOUND RUNNING A JOB never takes the renewal from the request's newer lease.
func TestABusyFailedLaunchLeavesTheRequestsNewerLeaseRenewed(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostLease(t)
		newer := holdRunning(t, f.l, f.a, "billet-4vcpu-a", 8)

		f.l.mu.Lock()
		delete(f.l.running, 8)
		f.l.running[7] = newer
		f.l.confirmed[newer.ID] = time.Now()
		f.l.mu.Unlock()

		member, err := f.a.PoolRunnerByLease(t.Context(), f.lease.ID)
		if err != nil {
			t.Fatalf("read the older lease's runner: %v", err)
		}
		if err := f.l.keepBusyLaunch(t.Context(), member); err != nil {
			t.Fatalf("keepBusyLaunch: %v", err)
		}

		// PAST ITS TTL, renewed all the while.
		for range 4 {
			time.Sleep(lostLeaseTTL / 2)
			f.pass(t, t.Context())
		}
		if _, err := f.a.Reap(t.Context()); err != nil {
			t.Fatalf("Reap: %v", err)
		}

		f.l.mu.Lock()
		held := f.l.running[7]
		f.l.mu.Unlock()
		if held == nil || held.ID != newer.ID {
			t.Fatalf("the request runs under %+v, want its newer lease", held)
		}
		if got, err := f.a.Lease(t.Context(), newer.ID); err != nil || got.Phase == alloc.PhaseQuarantine {
			t.Fatalf("the newer lease = %+v, %v, want one still renewed", got, err)
		}
		f.untouched(t, "with a newer lease in its place")
	})
}

// A RELEASE STILL OWED FOR ANOTHER LEASE of the request is not lost to a late failure's question.
func TestAFailedLaunchDoesNotReplaceAnotherLeasesOwedRelease(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	other := *f.lease
	other.ID = strings.Repeat("0", 32)

	owed := &pendingCleanup{job: dispatch.Job{RequestID: failedLaunchRequest}, lease: &other, releaseOnly: true}
	f.l.mu.Lock()
	delete(f.l.running, failedLaunchRequest)
	keepUnder(f.l, failedLaunchRequest, owed)
	f.l.mu.Unlock()

	f.l.parkFailedLaunch(dispatch.Job{RequestID: failedLaunchRequest}, f.lease, false)

	f.l.mu.Lock()
	defer f.l.mu.Unlock()

	if got := f.l.work(workID(other.ID)); got != owed || !got.releaseOnly || got.lease.ID != other.ID {
		t.Fatalf("what is owed is now %+v, want the other lease's release", got)
	}
	if got := f.l.work(workID(f.lease.ID)); got == nil || !got.launchUnsettled {
		t.Fatalf("the failed launch's question is kept as %+v, want it asked as well", got)
	}
}

// onLine runs a function when a line starting with what it waits for is logged.
type onLine struct {
	slog.Handler
	line string
	then func()
}

func (h onLine) Enabled(context.Context, slog.Level) bool { return true }

func (h onLine) Handle(_ context.Context, r slog.Record) error {
	if strings.HasPrefix(r.Message, h.line) {
		h.then()
	}

	return nil
}

// A FAILED LAUNCH IS KNOWN AS ONE UNTIL ITS LEASE HAS LEFT THE RUNNING BOOK, or a heartbeat that
// finds it lost in between counts it as a running job's.
func TestAFailedLaunchIsKnownAsOneUntilItsLeaseIsLetGo(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, false, (*failedLaunch).unread)
	f.readable(t)

	f.l.mu.Lock()
	f.l.dropWork(workNumbered(f.l, failedLaunchRequest))
	f.l.mu.Unlock()

	// LOOKED AT INSIDE THE RELEASE, the last thing before the lease leaves the book, which reads
	// the allocator's clock.
	releasing, seen := false, 0
	f.l.log = slog.New(onLine{Handler: slog.DiscardHandler, line: "could not start the compute",
		then: func() { releasing = true }})
	f.clocked = func() {
		if !releasing {
			return
		}
		seen++

		f.l.mu.Lock()
		held, gone := f.l.running[failedLaunchRequest] != nil, f.l.gone[f.lease.ID]
		f.l.mu.Unlock()
		if !held || !gone {
			t.Errorf("held %t, known as failed %t, want both until it is let go", held, gone)
		}
	}

	if _, err := f.l.launchSettled(t.Context(), f.lease, dispatch.Job{RequestID: failedLaunchRequest},
		errors.New("the node could not start it")); err != nil {
		t.Fatal(err)
	}
	f.clocked = nil

	if seen == 0 {
		t.Fatal("nothing looked while the lease was released, so this proves nothing")
	}
	f.settled(t)
}

// A FAILED LAUNCH IS NOT PARKED OVER A NEWER LEASE OF ITS REQUEST, whose completion the
// parked question would take for its own.
func TestAFailedLaunchIsNotParkedOverTheRequestsNewerLease(t *testing.T) {
	t.Parallel()

	for _, newer := range []bool{true, false} {
		t.Run(fmt.Sprintf("newer=%t", newer), func(t *testing.T) {
			t.Parallel()

			f := newFailedLaunch(t, true, (*failedLaunch).unread)

			older := *f.lease
			if newer {
				older.ID = strings.Repeat("0", 32)
			}

			f.l.mu.Lock()
			f.l.dropWork(workNumbered(f.l, failedLaunchRequest))
			f.l.mu.Unlock()

			f.l.parkFailedLaunch(dispatch.Job{RequestID: failedLaunchRequest}, &older, false)

			f.l.mu.Lock()
			defer f.l.mu.Unlock()

			if parked := underNumber(f.l, failedLaunchRequest) != nil; parked == newer {
				t.Fatalf("parked %t with a newer lease %t", parked, newer)
			}
			if held := f.l.running[failedLaunchRequest]; held == nil || held.ID != f.lease.ID {
				t.Fatalf("the request runs under %+v, want the lease it had", held)
			}
		})
	}
}
