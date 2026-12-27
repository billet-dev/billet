package server

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/state"
)

func assertRunnerEnd(t *testing.T, a *alloc.Allocator, leaseID, cause string, runnerID int64) {
	t.Helper()

	got, err := a.RunnerEndOf(t.Context(), leaseID)
	if err != nil {
		t.Fatalf("RunnerEndOf: %v", err)
	}

	if got.Cause != cause || got.RunnerID != runnerID {
		t.Errorf("the proof on lease %s is %q of runner %d, want %q of %d", leaseID, got.Cause, got.RunnerID,
			cause, runnerID)
	}
}

// A COMPLETION PROVES THE RUNNER IT NAMES IS OVER, and no other (#2665): its request number finds a
// lease, and GitHub may have run the job on another one's runner. The destroy is refused throughout,
// so that the leases are still there to read.
func TestACompletionProvesOnlyTheRunnerItNamesIsOver(t *testing.T) {
	t.Parallel()

	tiers := []config.Tier{tier("billet-4vcpu-a")}

	for name, tc := range map[string]struct {
		// runner is the completion's runner name, given the lease its request finds and another.
		runner       func(own, other string) string
		own, another string
	}{
		"its own lease's": {func(own, _ string) string { return provider.InstanceName(own) },
			alloc.RunnerCompleted, ""},
		"none":                 {func(string, string) string { return "" }, "", ""},
		"another lease's":      {func(_, other string) string { return provider.InstanceName(other) }, "", alloc.RunnerCompleted},
		"one that is no lease": {func(string, string) string { return "somebody-elses" }, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a := newAllocator(t, alloc.Limits{MaxVCPU: 32, MaxMemory: 128 * config.GiB}, tiers)
			l := NewListener(a, tiers[0].Label, &fakeSession{}, WithCompletionStore(openState(t)),
				WithRunner(&fakeRunner{onDestroy: func(int64) error { return errors.New("the holder is gone") }}))

			own := holdRunning(t, l, a, tiers[0].Label, 31)
			other := holdRunning(t, l, a, tiers[0].Label, 32)

			disposition, err := l.recordCompletion(t.Context(), dispatch.Job{RequestID: 31, RunID: 310, Result: "Succeeded",
				CompletionID: 1, RunnerID: 77, RunnerName: tc.runner(own.ID, other.ID)})
			if err != nil || disposition != state.PendingCompletionActionable {
				t.Fatalf("recordCompletion = %v, %v, so this proves nothing", disposition, err)
			}

			id := func(cause string) int64 {
				if cause == "" {
					return 0
				}

				return 77
			}
			assertRunnerEnd(t, a, own.ID, tc.own, id(tc.own))
			assertRunnerEnd(t, a, other.ID, tc.another, id(tc.another))
		})
	}
}

// THE NAME IS NOT ALWAYS THE LEASE'S: GitHub may register a runner under another than it was asked for,
// so one the pool has on another lease, or a pool that cannot be read, proves nothing of either.
func TestACompletionOfAnotherLeasesRunnerProvesNothing(t *testing.T) {
	t.Parallel()

	tiers := []config.Tier{tier("billet-4vcpu-a")}

	requests := map[string]int64{"own": 31, "other": 32}

	for name, tc := range map[string]struct {
		// registered is whose row holds the name: its own lease's, another's, or nobody's.
		registered string
		unread     bool
		cause      string
	}{
		"another lease's":    {registered: "other"},
		"its own":            {registered: "own", cause: alloc.RunnerCompleted},
		"nobody's":           {cause: alloc.RunnerCompleted},
		"the pool is unread": {unread: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			db := openState(t)

			a, err := alloc.New(db, alloc.Limits{MaxVCPU: 32, MaxMemory: 128 * config.GiB}, tiers)
			if err != nil {
				t.Fatalf("alloc.New: %v", err)
			}

			registerDefaultHosts(t, a)

			l := NewListener(a, tiers[0].Label, &fakeSession{})
			leases := map[string]*alloc.Lease{"own": holdRunning(t, l, a, tiers[0].Label, requests["own"]),
				"other": holdRunning(t, l, a, tiers[0].Label, requests["other"])}
			runner := provider.InstanceName(leases["own"].ID)

			if on := leases[tc.registered]; on != nil {
				if err := a.RegisterPoolRunner(t.Context(), alloc.PoolRunner{LeaseID: on.ID, Tier: tiers[0].Label,
					LaunchRequestID: requests[tc.registered], RunnerID: 77, RunnerName: runner}); err != nil {
					t.Fatalf("RegisterPoolRunner: %v", err)
				}
			}

			if tc.unread {
				if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
					_, err := tx.ExecContext(t.Context(), `DROP TABLE pool_runners`)

					return err
				}); err != nil {
					t.Fatalf("drop the pool's rows: %v", err)
				}
			}

			l.recordJobResult(t.Context(), dispatch.Job{RequestID: 31, RunID: 310, Result: "Succeeded", RunnerID: 77,
				RunnerName: runner}, "", true)

			id := int64(0)
			if tc.cause != "" {
				id = 77
			}

			assertRunnerEnd(t, a, leases["own"].ID, tc.cause, id)
			assertRunnerEnd(t, a, leases["other"].ID, "", 0)
		})
	}
}

// NOR DOES ONE RESTORED AFTER A CRASH: it keeps no runner name, and its lease was found by its
// request number.
func TestARestoredCompletionProvesNoRunnerOver(t *testing.T) {
	t.Parallel()

	tiers := []config.Tier{tier("billet-4vcpu-a")}
	a := newAllocator(t, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, tiers)
	db := openState(t)
	l := NewListener(a, tiers[0].Label, &fakeSession{}, WithCompletionStore(db), WithRunner(&fakeRunner{}))
	lease := holdRunning(t, l, a, tiers[0].Label, 41)

	if _, err := db.PutPendingCompletion(t.Context(), state.PendingCompletion{
		Tier: tiers[0].Label, RequestID: 41, RunID: 410, Result: "Succeeded", LeaseID: lease.ID,
		LeaseEpoch: lease.Epoch, Outcome: string(alloc.PhaseDone), MessageID: 7, JobID: "job-41",
		JobRunnerAssignedAt: "2026-11-04T09:48:27Z", JobFinishedAt: "2026-11-04T09:52:30Z",
	}); err != nil {
		t.Fatalf("PutPendingCompletion: %v", err)
	}

	restarted := NewListener(a, tiers[0].Label, &fakeSession{}, WithCompletionStore(db), WithRunner(&fakeRunner{}))
	if err := restarted.restoreCompletions(t.Context()); err != nil {
		t.Fatalf("restoreCompletions: %v", err)
	}

	if got, err := a.RecordedJobResult(t.Context(), lease.ID); err != nil || got != "Succeeded" {
		t.Fatalf("the restore recorded %q, %v, so this test proves nothing", got, err)
	}

	assertRunnerEnd(t, a, lease.ID, "", 0)
}

// A TEARDOWN'S REMOVAL IS PROOF ONLY WHERE GITHUB ACCEPTED IT. A runner it does not list leaves the
// lease deregistered and proves nothing, and one it refuses to remove is running a job.
func TestARemovalProvesARunnerOverOnlyWhereGitHubAcceptedIt(t *testing.T) {
	t.Parallel()

	tiers := []config.Tier{tier("billet-4vcpu-a")}

	for name, tc := range map[string]struct {
		listed, busy bool
		cause        string
		id           int64
	}{
		"accepted":   {listed: true, cause: alloc.RunnerRemoved, id: 79},
		"not listed": {},
		"busy":       {listed: true, busy: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a := newAllocator(t, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, tiers)
			registry := &fakeRunnerRegistry{listed: map[string]int64{}, busy: map[string]bool{}}
			l := NewListener(a, tiers[0].Label, &fakeSession{}, WithRunnerRegistry(registry),
				WithRunner(&fakeRunner{onDestroy: func(int64) error { return errors.New("the holder is gone") }}))

			lease := holdRunning(t, l, a, tiers[0].Label, 7)
			runner := provider.InstanceName(lease.ID)

			if tc.listed {
				registry.listed[runner] = 79
			}
			registry.busy[runner] = tc.busy

			if err := l.destroyCompleted(t.Context(), dispatch.Job{RequestID: 7}, lease, alloc.PhaseDone); err == nil {
				t.Fatal("destroyCompleted returned nil; the destroy that failed should surface")
			}

			if len(registry.names) != 1 || registry.names[0] != runner {
				t.Fatalf("asked to remove %v, want this lease's runner", registry.names)
			}

			assertRunnerEnd(t, a, lease.ID, tc.cause, tc.id)
		})
	}
}

// AN IDLE MEMBER GITHUB DELETED BY ITS ID IS PROVED OVER as the DELETE is accepted, before its
// teardown, which may find the process holding its machine gone; a refused DELETE proves nothing.
func TestAWithdrawnMembersRunnerIsProvedOver(t *testing.T) {
	for name, tc := range map[string]struct {
		refused error
		cause   string
		id      int64
	}{
		"accepted": {cause: alloc.RunnerRemoved, id: 10899},
		"refused":  {refused: errors.New("not confirmed")},
	} {
		t.Run(name, func(t *testing.T) {
			offline := RunnerState{Present: true}
			f := newOfflineFixtureOf(t, &inspectingRegistry{withdrawErr: tc.refused}, 1)
			f.reg.byName = map[string][]RunnerState{f.names[0]: {offline, offline}}

			var seen alloc.RunnerEnd
			f.duringDestroy = func() {
				var err error
				if seen, err = f.a.RunnerEndOf(t.Context(), f.lease.ID); err != nil {
					t.Errorf("RunnerEndOf: %v", err)
				}
			}

			f.reconcileAt(t, 0)
			f.reconcileAt(t, offlineIdleAfter)
			f.reconcileAt(t, offlineIdleAfter+offlineInspectEvery+offlineGrace+time.Minute)

			if len(f.reg.withdrawn) != 1 {
				t.Fatalf("withdrew %v, want one DELETE", f.reg.withdrawn)
			}

			if tc.refused != nil {
				assertRunnerEnd(t, f.a, f.lease.ID, "", 0)

				return
			}

			if seen.Cause != tc.cause || seen.RunnerID != tc.id {
				t.Errorf("at its destroy the proof was %+v, want %s of %d", seen, tc.cause, tc.id)
			}
		})
	}
}
