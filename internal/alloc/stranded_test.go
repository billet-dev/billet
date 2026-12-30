package alloc

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// A LAUNCH THAT STARTED NOTHING IS LISTED WITH WHAT ITS JOB IS READ BY, until its job
// is decided, and is decided once: a second decision changes nothing and says so.
func TestALaunchMissIsListedUntilItIsDecidedOnce(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB},
		[]config.Tier{tier("billet-4vcpu", 4, 16*config.GiB)})
	ended := time.Date(2026, 11, 20, 7, 55, 45, 0, time.UTC)

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, row := range []struct{ lease, reason string }{
			{"missed", "billet:launch-failed"}, {"ran", ""}, {"held", "billet:held-past-limit"},
		} {
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO job_history
				(lease_id, tier, queued_at, finished_at, repo, run_id, github_job_id, job_name, failure_reason)
				VALUES ($1, 'billet-4vcpu', $2, $2, 'acme/app', 42, 'job-1', 'Lint App', $3)`,
				row.lease, ts(ended), row.reason); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	misses, err := a.LaunchMisses(t.Context(), ended.Add(-time.Hour), LaunchMissCursor{}, 10)
	if err != nil {
		t.Fatalf("LaunchMisses: %v", err)
	}
	want := LaunchMiss{LeaseID: "missed", Tier: "billet-4vcpu", Owner: "acme", Repository: "app", RunID: 42,
		JobID: "job-1", JobName: "Lint App", Ended: ended}
	if len(misses) != 1 || misses[0] != want {
		t.Fatalf("LaunchMisses = %+v, want only %+v", misses, want)
	}

	if decided, err := a.DecideStranded(t.Context(), "missed", StrandedJob, ended.Add(20*time.Minute)); err != nil || !decided {
		t.Fatalf("the first decision = %v, %v; want decided", decided, err)
	}
	if decided, err := a.DecideStranded(t.Context(), "missed", StrandedOffered, ended.Add(30*time.Minute)); err != nil || decided {
		t.Fatalf("a second decision = %v, %v; want it refused", decided, err)
	}
	if _, err := a.DecideStranded(t.Context(), "missed", "lost", ended); err == nil {
		t.Fatal("a decision outside the closed set was accepted")
	}

	var got string
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), `SELECT stranded FROM job_history WHERE lease_id = 'missed'`).Scan(&got)
	}); err != nil {
		t.Fatalf("read the decision: %v", err)
	}
	if got != string(StrandedJob) {
		t.Fatalf("the row says %q, want the first decision", got)
	}

	if misses, err := a.LaunchMisses(t.Context(), ended.Add(-time.Hour), LaunchMissCursor{}, 10); err != nil || len(misses) != 0 {
		t.Fatalf("a decided launch is still listed: %+v, %v", misses, err)
	}
}

// A WITHDRAWN LAUNCH IS LISTED WHICHEVER RELEASE CONCLUDED IT (#2775): one as earlier ones
// did, failed, and one as this one does, withdrawn, side by side as an upgrade leaves them.
func TestAWithdrawnLaunchIsListedWhicheverReleaseConcludedIt(t *testing.T) {
	t.Parallel()

	tiers := []config.Tier{tier("billet-4vcpu", 4, 8*config.GiB)}
	a := newAllocator(t, Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, tiers)

	want := make([]string, 0, 2)
	for _, conclusion := range []string{string(PhaseFailed), ConclusionWithdrawn} {
		lease := launchingLease(t, a, tiers[0].Label)
		release := a.ReleaseWithdrawn
		if conclusion == string(PhaseFailed) {
			release = func(ctx context.Context, id string, epoch int64) error {
				return a.ReleaseFailed(ctx, id, epoch, LaunchFailedReason)
			}
		}
		if err := release(t.Context(), lease.ID, lease.Epoch); err != nil {
			t.Fatalf("release: %v", err)
		}
		if got, err := a.HistoryOutcome(t.Context(), lease.ID); err != nil || got != conclusion {
			t.Fatalf("the row is concluded as %q (%v), want %q", got, err, conclusion)
		}
		// EACH A JOB OF ITS OWN: one offered again is not stranded.
		if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `UPDATE job_history SET job_name = $1 WHERE lease_id = $2`,
				"job "+conclusion, lease.ID)

			return err
		}); err != nil {
			t.Fatalf("name its job: %v", err)
		}
		want = append(want, lease.ID)
	}

	misses, err := a.LaunchMisses(t.Context(), time.Now().Add(-time.Hour), LaunchMissCursor{}, 10)
	if err != nil {
		t.Fatalf("LaunchMisses: %v", err)
	}
	got := make([]string, 0, len(misses))
	for i := range misses {
		got = append(got, misses[i].LeaseID)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("LaunchMisses lists %v, want both of %v", got, want)
	}

	// DECIDED, EACH ONCE.
	for _, id := range want {
		if decided, err := a.DecideStranded(t.Context(), id, StrandedJob, time.Now()); err != nil || !decided {
			t.Fatalf("the decision on %s = %v, %v; want decided", id, decided, err)
		}
	}
}

// A LATER LEASE THAT ENDED WITHOUT STARTING, ITS JOB NEVER NAMED, IS NOT WAITED ON: no
// message will name it (a completion that names no runner names no lease, #1662), so the
// count leaves it to GitHub's record, as the decision does; one still to start is waited on.
func TestALaterLeaseThatEndedUnnamedIsNotWaitedOn(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB},
		[]config.Tier{tier("billet-4vcpu", 4, 16*config.GiB)})
	ended := time.Date(2026, 11, 20, 7, 55, 45, 0, time.UTC)
	later := ended.Add(time.Minute)

	seed := func(lease string, finished bool) {
		t.Helper()

		if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
			var finishedAt any
			if finished {
				finishedAt = ts(later.Add(time.Minute))
			}

			_, err := tx.ExecContext(t.Context(), `INSERT INTO job_history
				(lease_id, tier, queued_at, finished_at, repo, run_id, github_job_id, job_name, failure_reason)
				VALUES ($1, 'billet-4vcpu', $2, $3, '', 42, '', '', '')`, lease, ts(later), finishedAt)

			return err
		}); err != nil {
			t.Fatalf("seed %s: %v", lease, err)
		}
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO job_history
			(lease_id, tier, queued_at, finished_at, repo, run_id, github_job_id, job_name, failure_reason)
			VALUES ('missed', 'billet-4vcpu', $1, $1, 'acme/app', 42, 'job-1', 'Lint App', 'billet:launch-failed')`,
			ts(ended))

		return err
	}); err != nil {
		t.Fatalf("seed the miss: %v", err)
	}

	seed("cancelled-unrun", true)

	if got, err := a.LaterLeasesOfJob(t.Context(), "billet-4vcpu", 42, "Lint App", ended); err != nil ||
		got.Unnamed != 0 || got.Same != 0 {
		t.Fatalf("with only a later lease that ended unnamed: %+v, %v; want nothing waited on", got, err)
	}

	seed("launching", false)

	if got, err := a.LaterLeasesOfJob(t.Context(), "billet-4vcpu", 42, "Lint App", ended); err != nil ||
		got.Unnamed != 1 {
		t.Fatalf("with a later lease still to start: %+v, %v; want it waited on", got, err)
	}

	// THE DECISION SAYS THE SAME IN ITS WRITE: held by the lease still to start, and taken
	// once only the one that ended unnamed is left.
	if decided, err := a.DecideStranded(t.Context(), "missed", StrandedJob, later.Add(time.Hour)); err != nil || decided {
		t.Fatalf("decided %v, %v with a later lease still to start; want it held", decided, err)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DELETE FROM job_history WHERE lease_id = 'launching'`)

		return err
	}); err != nil {
		t.Fatalf("remove the lease still to start: %v", err)
	}

	if decided, err := a.DecideStranded(t.Context(), "missed", StrandedJob, later.Add(time.Hour)); err != nil || !decided {
		t.Fatalf("decided %v, %v with only a later lease that ended unnamed; want it decided", decided, err)
	}
}
