package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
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
}

const failedLaunchRequest = 11

// newFailedLaunch fails one launch. registered says whether it had registered a runner, and
// broken stops the ledger answering before the listener asks.
func newFailedLaunch(t *testing.T, registered bool, broken func(*failedLaunch) error) *failedLaunch {
	t.Helper()

	f := &failedLaunch{db: openState(t), registry: &fakeRunnerRegistry{}, now: time.Now()}
	tiers := []config.Tier{tier("billet-4vcpu-a")}

	a, err := alloc.New(f.db, alloc.Limits{MaxVCPU: 4, MaxMemory: 16 * config.GiB}, tiers,
		alloc.WithClock(func() time.Time { return f.now }))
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

// completes parks GitHub's completion of the launch's request, recorded first as a message's is.
// One of a job that ran names its runner; a cancelled one names none.
func (f *failedLaunch) completes(t *testing.T, jobID, result string) {
	t.Helper()

	f.l.backgroundLaunches = true
	job := dispatch.Job{RequestID: failedLaunchRequest, RunID: 101, JobID: jobID, Result: result, CompletionID: 5}
	if result == "Succeeded" {
		job.RunnerName = f.runner.name
	}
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
	if entry := f.l.cleanup[failedLaunchRequest]; entry == nil || !entry.launchUnsettled {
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

	if f.l.running[failedLaunchRequest] != nil || f.l.cleanup[failedLaunchRequest] != nil {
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
			held, entry := f.l.running[failedLaunchRequest], f.l.cleanup[failedLaunchRequest]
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

// GitHub can cancel the job while the question is open, and that completion is settled too.
func TestACompletionThatFindsAFailedLaunchUnsettledIsSettledWithIt(t *testing.T) {
	t.Parallel()

	for name, registered := range map[string]bool{"registered": true, "not registered": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFailedLaunch(t, registered, (*failedLaunch).unread)
			f.completes(t, "", "Canceled")

			f.readable(t)
			f.settle(t)

			f.settled(t)
			// NO JOB RAN, whichever way that was learned.
			f.outcomes(t, alloc.PhaseFailed)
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
			if entry := f.l.cleanup[failedLaunchRequest]; entry == nil || !entry.launchUnsettled {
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
			if entry := f.l.cleanup[failedLaunchRequest]; entry != nil {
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
	var statuses []string
	done := make(chan struct{})
	if err := f.db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(),
			`UPDATE pool_runners SET status = 'busy', job_id = 'job-12'`); err != nil {
			return err
		}
		go func() {
			defer close(done)

			member, err := f.l.claimFailedLaunch(t.Context(), f.lease.ID)
			statuses = append(statuses, fmt.Sprint(member.Status, " ", err))
		}()
		time.Sleep(300 * time.Millisecond)

		return nil
	}); err != nil {
		t.Fatal(err)
	}
	<-done

	if want := alloc.PoolRunnerBusy + " <nil>"; !slices.Equal(statuses, []string{want}) {
		t.Errorf("the claim answered %v, want %q", statuses, want)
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

// ONE PROVED GONE AND THEN LOST TO ITS EXPIRY owes no destroy, which would name a machine that is over.
func TestALostLeaseOfAMachineProvedGoneOwesNoDestroy(t *testing.T) {
	t.Parallel()

	for name, gone := range map[string]bool{"proved gone": true, "not known": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			only := tier("billet-4vcpu-a")
			a := newAllocator(t, alloc.Limits{MaxVCPU: 4, MaxMemory: 16 * config.GiB}, []config.Tier{only})
			l := NewListener(a, only.Label, &fakeSession{}, WithRunner(&fakeRunner{}))
			lease := holdRunning(t, l, a, only.Label, 7)
			if err := a.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseDone); err != nil {
				t.Fatal(err)
			}
			if gone {
				l.provedGone(lease.ID)
			}

			l.heartbeatPass(t.Context())

			if l.running[7] != nil {
				t.Fatal("the lost lease is still renewed, so this proves nothing")
			}
			if owed := l.cleanup[7] != nil; owed == gone {
				t.Errorf("a destroy is owed: %v, with the machine proved gone: %v", owed, gone)
			}
		})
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
			if entry := f.l.cleanup[failedLaunchRequest]; entry != nil {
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
					f.l.cleanup = map[int64]*pendingCleanup{failedLaunchRequest: {
						job: dispatch.Job{RequestID: failedLaunchRequest}}}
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
