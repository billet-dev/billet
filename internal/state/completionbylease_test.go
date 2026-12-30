package state

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

// TWO LEASES WITH ONE REQUEST EACH KEEP THEIR OWN COMPLETION, in one message or two, and what is
// written of one says nothing of the other: marked settled, the other's lease would be ended by nobody
// after a restart.
func TestTwoLeasesOfARequestKeepTheirOwnCompletions(t *testing.T) {
	t.Parallel()

	for _, message := range []int64{4, 5, 6} {
		t.Run(fmt.Sprintf("message %d", message), func(t *testing.T) {
			t.Parallel()

			db := open(t)
			ctx := t.Context()
			for lease, m := range map[string]int64{"a": 5, "b": message} {
				if got, err := db.PutPendingCompletion(ctx, PendingCompletion{Tier: "linux", RequestID: 77,
					Result: "result-" + lease, MessageID: m, LeaseID: lease, Outcome: "done"}); err != nil ||
					got != PendingCompletionActionable {
					t.Fatalf("lease %s: %v, %v", lease, got, err)
				}
			}
			want := func(rows ...string) {
				t.Helper()

				kept, err := db.PendingCompletions(ctx, "linux")
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for i := range kept {
					got = append(got, fmt.Sprintf("%s %s settled=%t told=%t", kept[i].LeaseID, kept[i].Result,
						kept[i].Retired, kept[i].Acknowledged))
				}
				slices.Sort(got)
				if !slices.Equal(got, rows) {
					t.Errorf("the ledger keeps %q, want %q", got, rows)
				}
			}
			if _, err := db.RetirePendingCompletion(ctx, "linux", 77, "a"); err != nil {
				t.Fatal(err)
			}
			want("a result-a settled=true told=false", "b result-b settled=false told=false")
			if err := db.AcknowledgePendingCompletion(ctx, "linux", 77, "b"); err != nil {
				t.Fatal(err)
			}
			want("a result-a settled=true told=false", "b result-b settled=false told=true")
			if acknowledged, err := db.RetirePendingCompletion(ctx, "linux", 77, "b"); err != nil || !acknowledged {
				t.Errorf("settled: acknowledged %t, %v; GitHub was told", acknowledged, err)
			}
			want("a result-a settled=true told=false")
			if err := db.AcknowledgePendingCompletion(ctx, "linux", 77, "a"); err != nil {
				t.Fatal(err)
			}
			want()
		})
	}
}

// ONE GITHUB GAVE NO RESULT FOR IS KEPT, as long as a message brought it, and a later copy fills it in.
func TestACompletionWithNoResultIsKeptUntilOneIsTold(t *testing.T) {
	t.Parallel()

	db := open(t)
	c := PendingCompletion{Tier: "linux", RequestID: 77, MessageID: 5, LeaseID: "a", Outcome: "done"}
	for _, told := range []struct{ result, want string }{{"", ""}, {"Failed", "Failed"}, {"", "Failed"}} {
		c.Result = told.result
		if _, err := db.PutPendingCompletion(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		if rows, err := db.PendingCompletions(t.Context(), "linux"); err != nil || len(rows) != 1 ||
			rows[0].Result != told.want {
			t.Errorf("told %q it keeps %+v, %v; want %q", told.result, rows, err, told.want)
		}
	}
}

// WHAT AN OLDER RELEASE KEPT FOR A RUNNER GITHUB NAMED IS KEPT WHOLE, on both engines, and settles as it
// would have. What it kept for a completion that named none is not: it says nothing of any machine.
func TestCompletionsWrittenAtVersion190SurviveVersion191(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		dir := t.TempDir()
		exerciseCompletionByLease(t, "INTEGER", func(ctx context.Context) (*DB, error) { return Open(ctx, dir) })
	})

	t.Run("postgres", func(t *testing.T) {
		dsn := requirePostgres(t)
		dir := t.TempDir()
		exerciseCompletionByLease(t, "BIGINT", func(ctx context.Context) (*DB, error) { return OpenPostgres(ctx, dir, dsn) })
	})
}

func exerciseCompletionByLease(t *testing.T, integer string, open func(context.Context) (*DB, error)) {
	t.Helper()

	ctx := t.Context()
	db, err := open(ctx)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		for _, stmt := range undoCompletionByLease {
			if _, err := tx.ExecContext(ctx, strings.ReplaceAll(stmt, "INTEGER", integer)); err != nil {
				return fmt.Errorf("%s: %w", stmt, err)
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO pending_completions
			(tier, request_id, run_id, result, lease_id, lease_epoch, outcome, release_only, lease_node,
			 message_id, retired, acknowledged, job_id, job_owner, job_repository, job_workflow_ref,
			 job_event, job_runner_assigned_at, job_finished_at) VALUES
			('linux', 1, 11, 'Succeeded', 'lease-1', 4, 'failed', 0, 'host-1', 5, 0, 1, 'job-1', 'acme', 'api', 'ref', 'push', 'at', 'then'),
			('linux', 2, 12, 'Failed', '', 0, '', 0, '', 6, 0, 0, '', '', '', '', '', '', ''),
			('linux', 3, 13, 'Canceled', 'lease-3', 1, 'done', 0, '', 7, 1, 0, '', '', '', '', '', 'at', ''),
			('linux', 4, 14, 'Canceled', 'lease-4', 1, 'done', 0, '', 8, 0, 0, '', '', '', '', '', '', 'then'),
			('linux', 5, 15, 'Canceled', 'lease-5', 1, 'done', 1, '', 9, 0, 0, '', '', '', '', '', '', ''),
			('linux', 6, 16, 'Canceled', 'lease-6', 1, 'done', 0, 'host-1', 10, 0, 0, '', '', '', '', '', '', ''),
			('linux', 7, 17, 'Succeeded', 'lease-7', 1, 'done', 0, '', 11, 0, 0, '', '', '', '', '', '', ''),
			('linux', -4, 18, 'Canceled', '', 0, '', 0, '', 12, 1, 1, '', '', '', '', '', '', ''),
			('macos', 1, 19, 'Succeeded', 'lease-9', 2, 'done', 0, 'host-2', 5, 0, 0, '', '', '', '', '', '', '')`)

		return err
	}); err != nil {
		t.Fatalf("wind the ledger back: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	var said strings.Builder
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&said, nil)))
	db, err = open(ctx)
	slog.SetDefault(was)
	if err != nil {
		t.Fatalf("reopen, applying the migration against those rows: %v", err)
	}
	if !strings.Contains(said.String(), "kept=6 dropped=3") {
		t.Errorf("the migration said %q, want how many rows it kept and dropped", said.String())
	}
	t.Cleanup(func() { _ = db.Close() })

	// AND SAID ONLY WHERE THERE WERE ANY, never by a new deployment's first start.
	said.Reset()
	slog.SetDefault(slog.New(slog.NewTextHandler(&said, nil)))
	fresh, err := Open(ctx, t.TempDir())
	slog.SetDefault(was)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	if strings.Contains(said.String(), "dropped=") {
		t.Errorf("a new ledger's migration said %q", said.String())
	}

	linux := []PendingCompletion{
		{Tier: "linux", RequestID: 1, RunID: 11, Result: "Succeeded", LeaseID: "lease-1", LeaseEpoch: 4,
			LeaseNode: "host-1", Outcome: "failed", MessageID: 5, Acknowledged: true, JobID: "job-1",
			JobOwner: "acme", JobRepository: "api", JobWorkflowRef: "ref", JobEvent: "push",
			JobRunnerAssignedAt: "at", JobFinishedAt: "then"},
		{Tier: "linux", RequestID: 3, RunID: 13, Result: "Canceled", LeaseID: "lease-3", LeaseEpoch: 1,
			Outcome: "done", MessageID: 7, Retired: true, JobRunnerAssignedAt: "at"},
		{Tier: "linux", RequestID: 4, RunID: 14, Result: "Canceled", LeaseID: "lease-4", LeaseEpoch: 1,
			Outcome: "done", MessageID: 8, JobFinishedAt: "then"},
		{Tier: "linux", RequestID: 5, RunID: 15, Result: "Canceled", LeaseID: "lease-5", LeaseEpoch: 1,
			Outcome: "done", MessageID: 9, ReleaseOnly: true},
		{Tier: "linux", RequestID: 7, RunID: 17, Result: "Succeeded", LeaseID: "lease-7", LeaseEpoch: 1,
			Outcome: "done", MessageID: 11},
	}
	if got, err := db.PendingCompletions(ctx, "linux"); err != nil || !slices.Equal(got, linux) {
		t.Fatalf("after the migration: %+v, %v\nwant %+v", got, err, linux)
	}

	// SETTLED AND ACKNOWLEDGED, in whichever order the older release left each.
	for i := range linux {
		if _, err := db.RetirePendingCompletion(ctx, "linux", linux[i].RequestID, linux[i].LeaseID); err != nil {
			t.Fatalf("RetirePendingCompletion(%d): %v", linux[i].RequestID, err)
		}
		if err := db.AcknowledgePendingCompletion(ctx, "linux", linux[i].RequestID, linux[i].LeaseID); err != nil {
			t.Fatalf("AcknowledgePendingCompletion(%d): %v", linux[i].RequestID, err)
		}
	}
	if got, err := db.PendingCompletions(ctx, "linux"); err != nil || len(got) != 0 {
		t.Errorf("still kept once settled: %+v, %v", got, err)
	}
	if got, err := db.PendingCompletions(ctx, "macos"); err != nil || len(got) != 1 || got[0].LeaseID != "lease-9" {
		t.Errorf("another tier's: %+v, %v", got, err)
	}
}

// A COMPLETION WITH NO ROW LEFT WAS ACKNOWLEDGED, since only that removes one: its runner's row can go too.
func TestACompletionWithNoRowLeftWasAcknowledged(t *testing.T) {
	t.Parallel()

	if acknowledged, err := open(t).RetirePendingCompletion(t.Context(), "linux", 77, "gone"); err != nil || !acknowledged {
		t.Errorf("answered %t, %v, want it acknowledged", acknowledged, err)
	}
}

// A COMPLETION TOLD AGAIN KEEPS WHAT THE FIRST SAID and every step taken, and fills in only what it lacked.
func TestACompletionToldAgainFillsInWhatIsMissing(t *testing.T) {
	t.Parallel()

	first := PendingCompletion{Tier: "linux", RequestID: 77, LeaseID: "a", LeaseEpoch: 1, LeaseNode: "host-1", Outcome: "done",
		RunID: 1, Result: "r1", MessageID: 5, JobID: "j", JobOwner: "o1", JobRepository: "p1", JobWorkflowRef: "w1",
		JobEvent: "e1", JobRunnerAssignedAt: "s1", JobFinishedAt: "f1"}
	again := PendingCompletion{Tier: "linux", RequestID: 77, LeaseID: "a", LeaseEpoch: 2, LeaseNode: "host-2", Outcome: "failed",
		RunID: 2, Result: "r2", MessageID: 6, JobID: "j", JobOwner: "o2", JobRepository: "p2", JobWorkflowRef: "w2",
		JobEvent: "e2", JobRunnerAssignedAt: "s2", JobFinishedAt: "f2"}
	with := func(c PendingCompletion, change func(*PendingCompletion)) PendingCompletion {
		change(&c)

		return c
	}
	kept := with(first, func(c *PendingCompletion) {
		c.LeaseEpoch, c.LeaseNode, c.Outcome, c.MessageID = 2, "host-2", "failed", 6
	})
	bare := PendingCompletion{Tier: "linux", RequestID: 77, LeaseID: "a", Outcome: "done", MessageID: 5}
	other := with(again, func(c *PendingCompletion) { c.JobID = "k" })
	unnamed := with(again, func(c *PendingCompletion) { c.JobID = "" })
	release := func(c *PendingCompletion) { c.ReleaseOnly = true }

	for name, tc := range map[string]struct{ first, again, want PendingCompletion }{
		"the same job":         {first, again, kept},
		"naming no job":        {first, unnamed, kept},
		"the first named none": {bare, again, again},
		"another job":          {first, other, first},
		"with room given back": {with(first, release), again,
			with(first, func(c *PendingCompletion) { c.ReleaseOnly, c.MessageID = true, 6 })},
		"giving room back":    {first, with(again, release), with(kept, release)},
		"both giving it back": {with(first, release), with(again, release), with(kept, release)},
	} {
		db := open(t)
		for _, c := range []PendingCompletion{tc.first, tc.again} {
			if got, err := db.PutPendingCompletion(t.Context(), c); err != nil || got != PendingCompletionActionable {
				t.Fatalf("%s: %v, %v", name, got, err)
			}
		}
		if got, err := db.PendingCompletions(t.Context(), "linux"); err != nil || len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s: kept %+v, %v\nwant %+v", name, got, err, tc.want)
		}
	}
}

// A COMPLETION IS SETTLED BY ITS TIER, REQUEST AND LEASE, and one that lacks any is refused, never a
// silent nothing.
func TestAnUnnamedCompletionIsRefused(t *testing.T) {
	t.Parallel()

	db := open(t)
	for _, c := range []PendingCompletion{{RequestID: 77, LeaseID: "a"}, {Tier: "linux", LeaseID: "a"}, {Tier: "linux", RequestID: 77}} {
		if _, err := db.RetirePendingCompletion(t.Context(), c.Tier, c.RequestID, c.LeaseID); err == nil {
			t.Errorf("settled %+v", c)
		}
		if err := db.AcknowledgePendingCompletion(t.Context(), c.Tier, c.RequestID, c.LeaseID); err == nil {
			t.Errorf("acknowledged %+v", c)
		}
		c.Result, c.Outcome = "Succeeded", "done"
		want := "needs a tier and a non-zero request id"
		if c.LeaseID == "" {
			want = "needs the lease it ends"
		}
		if _, err := db.PutPendingCompletion(t.Context(), c); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("kept %+v: %v", c, err)
		}
	}
}

// AN UNREAD COMPLETION IS AN ERROR, not one that is acknowledged or none owed.
func TestACompletionThatCannotBeReadIsAnError(t *testing.T) {
	t.Parallel()

	db := open(t)
	if _, err := db.PutPendingCompletion(t.Context(), PendingCompletion{Tier: "linux", RequestID: 77, Result: "Succeeded",
		MessageID: 5, LeaseID: "a", Outcome: "done"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `ALTER TABLE pending_completions RENAME COLUMN job_event TO job_event_away`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := db.RetirePendingCompletion(t.Context(), "linux", 77, "a"); err == nil || !strings.Contains(err.Error(), "inspect") {
		t.Errorf("settling it answered %v, want the failed read", err)
	}
	if owed, err := db.OwedCompletions(t.Context()); err == nil {
		t.Errorf("owed %+v, want the failed read", owed)
	}
}
