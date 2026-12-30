package state

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// PendingCompletion is a GitHub result and capacity obligation the control
// plane must settle before the source message can be forgotten. It is kept for the
// lease its completion named the runner of, and that lease runs one job.
type PendingCompletion struct {
	Tier         string
	RequestID    int64
	RunID        int64
	Result       string
	LeaseID      string
	LeaseEpoch   int64
	LeaseNode    string
	Outcome      string
	ReleaseOnly  bool
	MessageID    int64
	Retired      bool
	Acknowledged bool
	// JobID, JobOwner, JobRepository, JobWorkflowRef and JobEvent are what the
	// COMPLETION said about its job, kept so a completion restored after a
	// restart can still be compared with the binding JobStarted recorded. Empty
	// means not recorded, which proves nothing.
	JobID          string
	JobOwner       string
	JobRepository  string
	JobWorkflowRef string
	JobEvent       string
	// JobRunnerAssignedAt and JobFinishedAt are GitHub's times for a completion that
	// named its runner, RFC 3339 on GitHub's clock. Empty is not recorded.
	JobRunnerAssignedAt string
	JobFinishedAt       string
}

// PendingCompletionDisposition says whether an incoming delivery may perform teardown.
type PendingCompletionDisposition uint8

const (
	// PendingCompletionActionable still needs settlement.
	PendingCompletionActionable PendingCompletionDisposition = iota
	// PendingCompletionRetired has already settled and exists only to stop replay.
	PendingCompletionRetired
)

// PutPendingCompletion durably records a result-delivery obligation. A lease runs one job, so
// another completion of the same lease is the same one told again, whichever message brought it.
func (db *DB) PutPendingCompletion(
	ctx context.Context,
	completion PendingCompletion,
) (PendingCompletionDisposition, error) {
	if err := completion.valid(); err != nil {
		return PendingCompletionActionable, err
	}

	disposition := PendingCompletionActionable
	err := db.Tx(ctx, func(tx *sql.Tx) error {
		q := WriteQueries(tx)
		next := completion

		row, err := q.PendingCompletionOfLease(ctx, ledgerdb.PendingCompletionOfLeaseParams{
			Tier: completion.Tier, RequestID: completion.RequestID, LeaseID: completion.LeaseID,
		})
		switch {
		case err == nil && intBool(row.Retired):
			disposition = PendingCompletionRetired

			return nil
		case err == nil:
			kept := pendingOf(&row)
			next.toldAgain(&kept)
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("state: inspect pending completion for %s request %d: %w",
				completion.Tier, completion.RequestID, err)
		}

		if err := q.UpsertPendingCompletion(ctx, ledgerdb.UpsertPendingCompletionParams{
			Tier:                next.Tier,
			RequestID:           next.RequestID,
			LeaseID:             next.LeaseID,
			RunID:               next.RunID,
			Result:              next.Result,
			LeaseEpoch:          next.LeaseEpoch,
			LeaseNode:           next.LeaseNode,
			Outcome:             next.Outcome,
			ReleaseOnly:         boolInt(next.ReleaseOnly),
			MessageID:           next.MessageID,
			Retired:             boolInt(next.Retired),
			Acknowledged:        boolInt(next.Acknowledged),
			JobID:               next.JobID,
			JobOwner:            next.JobOwner,
			JobRepository:       next.JobRepository,
			JobWorkflowRef:      next.JobWorkflowRef,
			JobEvent:            next.JobEvent,
			JobRunnerAssignedAt: next.JobRunnerAssignedAt,
			JobFinishedAt:       next.JobFinishedAt,
		}); err != nil {
			return fmt.Errorf("state: record pending completion for %s request %d: %w",
				completion.Tier, completion.RequestID, err)
		}

		return nil
	})

	return disposition, err
}

// toldAgain keeps what is on file of a completion told again: what it said first, and every step of
// its settlement already taken. A later copy only fills in what the first did not say, and one that
// contradicts its job says nothing.
func (completion *PendingCompletion) toldAgain(kept *PendingCompletion) {
	if completion.JobID != "" && kept.JobID != "" && completion.JobID != kept.JobID {
		*completion = *kept

		return
	}
	if kept.ReleaseOnly && !completion.ReleaseOnly {
		completion.ReleaseOnly, completion.Outcome = true, kept.Outcome
		completion.LeaseEpoch, completion.LeaseNode = kept.LeaseEpoch, kept.LeaseNode
	}
	completion.Acknowledged = completion.Acknowledged || kept.Acknowledged

	completion.RunID = cmp.Or(kept.RunID, completion.RunID)
	completion.Result = cmp.Or(kept.Result, completion.Result)
	completion.JobID = cmp.Or(kept.JobID, completion.JobID)
	completion.JobOwner = cmp.Or(kept.JobOwner, completion.JobOwner)
	completion.JobRepository = cmp.Or(kept.JobRepository, completion.JobRepository)
	completion.JobWorkflowRef = cmp.Or(kept.JobWorkflowRef, completion.JobWorkflowRef)
	completion.JobEvent = cmp.Or(kept.JobEvent, completion.JobEvent)
	completion.JobRunnerAssignedAt = cmp.Or(kept.JobRunnerAssignedAt, completion.JobRunnerAssignedAt)
	completion.JobFinishedAt = cmp.Or(kept.JobFinishedAt, completion.JobFinishedAt)
}

// RetirePendingCompletion durably makes replay a no-op before deletion is tried, and says whether
// GitHub had already been told the message is dealt with. One with no row left was.
func (db *DB) RetirePendingCompletion(ctx context.Context, tier string, requestID int64, leaseID string,
) (bool, error) {
	if strings.TrimSpace(tier) == "" || requestID == 0 || leaseID == "" {
		return false, errors.New("state: a pending completion retirement needs a tier, a non-zero request id and a lease")
	}

	acknowledged := true
	err := db.Tx(ctx, func(tx *sql.Tx) error {
		q := WriteQueries(tx)
		acknowledged = true

		row, err := q.PendingCompletionOfLease(ctx, ledgerdb.PendingCompletionOfLeaseParams{
			Tier: tier, RequestID: requestID, LeaseID: leaseID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("state: inspect pending completion for %s request %d: %w", tier, requestID, err)
		}
		acknowledged = intBool(row.Acknowledged)

		if err := q.RetirePendingCompletion(ctx, ledgerdb.RetirePendingCompletionParams{
			Tier: tier, RequestID: requestID, LeaseID: leaseID,
		}); err != nil {
			return fmt.Errorf("state: retire pending completion for %s request %d: %w", tier, requestID, err)
		}

		return deleteSettled(ctx, q, tier, requestID, leaseID)
	})

	return acknowledged, err
}

// AcknowledgePendingCompletion records that GitHub will not redeliver the completion of a lease.
func (db *DB) AcknowledgePendingCompletion(ctx context.Context, tier string, requestID int64, leaseID string) error {
	if strings.TrimSpace(tier) == "" || requestID == 0 || leaseID == "" {
		return errors.New("state: a pending completion identity needs a tier, a non-zero request id and a lease")
	}

	return db.Tx(ctx, func(tx *sql.Tx) error {
		q := WriteQueries(tx)

		if err := q.AcknowledgePendingCompletion(ctx, ledgerdb.AcknowledgePendingCompletionParams{
			Tier: tier, RequestID: requestID, LeaseID: leaseID,
		}); err != nil {
			return fmt.Errorf("state: acknowledge pending completion for %s request %d: %w", tier, requestID, err)
		}

		return deleteSettled(ctx, q, tier, requestID, leaseID)
	})
}

func deleteSettled(ctx context.Context, q WriteOps, tier string, requestID int64, leaseID string) error {
	if err := q.DeleteSettledCompletion(ctx, ledgerdb.DeleteSettledCompletionParams{
		Tier: tier, RequestID: requestID, LeaseID: leaseID,
	}); err != nil {
		return fmt.Errorf("state: remove settled completion for %s request %d: %w", tier, requestID, err)
	}

	return nil
}

// PendingCompletions returns one tier's obligations from the read-only pool.
func (db *DB) PendingCompletions(ctx context.Context, tier string) ([]PendingCompletion, error) {
	if strings.TrimSpace(tier) == "" {
		return nil, errors.New("state: pending completions need a tier")
	}

	var completions []PendingCompletion

	err := db.View(ctx, func(q Querier) error {
		rows, err := ReadQueries(q).ListPendingCompletions(ctx, tier)
		if err != nil {
			return fmt.Errorf("state: read pending completions for %s: %w", tier, err)
		}

		for i := range rows {
			completions = append(completions, pendingOf(&rows[i]))
		}

		return nil
	})

	return completions, err
}

// OwedCompletions returns every tier's completions that are not settled yet.
func (db *DB) OwedCompletions(ctx context.Context) ([]PendingCompletion, error) {
	var owed []PendingCompletion

	err := db.View(ctx, func(q Querier) error {
		rows, err := ReadQueries(q).ListOwedCompletions(ctx)
		if err != nil {
			return fmt.Errorf("state: read the completions still owed: %w", err)
		}

		owed = make([]PendingCompletion, 0, len(rows))
		for i := range rows {
			owed = append(owed, pendingOf(&rows[i]))
		}

		return nil
	})

	return owed, err
}

func pendingOf(r *ledgerdb.PendingCompletion) PendingCompletion {
	return PendingCompletion{
		Tier:                r.Tier,
		RequestID:           r.RequestID,
		RunID:               r.RunID,
		Result:              r.Result,
		LeaseID:             r.LeaseID,
		LeaseEpoch:          r.LeaseEpoch,
		LeaseNode:           r.LeaseNode,
		Outcome:             r.Outcome,
		ReleaseOnly:         intBool(r.ReleaseOnly),
		MessageID:           r.MessageID,
		Retired:             intBool(r.Retired),
		Acknowledged:        intBool(r.Acknowledged),
		JobID:               r.JobID,
		JobOwner:            r.JobOwner,
		JobRepository:       r.JobRepository,
		JobWorkflowRef:      r.JobWorkflowRef,
		JobEvent:            r.JobEvent,
		JobRunnerAssignedAt: r.JobRunnerAssignedAt,
		JobFinishedAt:       r.JobFinishedAt,
	}
}

func (completion *PendingCompletion) valid() error {
	if strings.TrimSpace(completion.Tier) == "" || completion.RequestID == 0 {
		return errors.New("state: a pending completion needs a tier and a non-zero request id")
	}
	// GITHUB CAN SEND A COMPLETION WITH NO RESULT, whose lease is still to end.
	if strings.TrimSpace(completion.Result) == "" && completion.MessageID == 0 {
		return errors.New("state: a pending completion needs a result or the message that brought it")
	}
	if completion.RunID < 0 {
		return errors.New("state: a pending completion cannot have a negative run id")
	}
	if completion.MessageID < 0 {
		return errors.New("state: a pending completion cannot have a negative message id")
	}
	if completion.LeaseNode != "" && strings.TrimSpace(completion.LeaseNode) == "" {
		return errors.New("state: a pending completion lease node cannot be whitespace")
	}
	if completion.LeaseEpoch < 0 {
		return errors.New("state: a pending completion cannot have a negative lease epoch")
	}
	if completion.Outcome != "" && completion.Outcome != "done" && completion.Outcome != "failed" {
		return errors.New("state: a pending completion outcome must be done or failed")
	}
	if strings.TrimSpace(completion.LeaseID) == "" {
		return errors.New("state: a pending completion needs the lease it ends")
	}
	if completion.Outcome == "" {
		return errors.New("state: a pending completion lease needs an outcome")
	}

	return nil
}
