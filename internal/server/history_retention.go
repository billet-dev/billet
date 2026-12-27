package server

import (
	"context"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
)

const (
	// historyBatchJobs is how many jobs one transaction deletes whole, and
	// historyBatches how many of those a pass takes.
	historyBatchJobs = 10
	historyBatches   = 500
	// runBatchRecords is how many of each record kept by run one transaction deletes,
	// and runBatches how many of those a pass takes.
	runBatchRecords = 500
	runBatches      = 100
	// historyPause is how long the writer is left alone after each of either. A commit now
	// and then folds SQLite's log into the ledger, and pays for every page written since
	// the last did: on a disk of 3,000 writes a second that commit held the writer for over
	// 50 ms in 24 of 33 with no pause between batches of 10, and for 309 ms at worst with
	// batches of 50 (2026-12-23). With this pause 100 batches in 3,000 did, two of them for
	// 1.0 and 1.9 s, unexplained (2026-12-24): a long hold is rarer, never bounded.
	historyPause = 50 * time.Millisecond
)

// pauseHistory waits out historyPause, and answers false once ctx ends.
func pauseHistory(ctx context.Context) bool {
	wait := time.NewTimer(historyPause)
	defer wait.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-wait.C:
		return true
	}
}

// WithJobHistoryRetention is server.job_history_retention and
// server.job_history_exported reaching the loop that deletes old jobs (#2519). The zero
// policy deletes nothing.
func WithJobHistoryRetention(p config.JobHistoryPolicy) ControlPlaneOption {
	return func(s *Server) { s.historyPolicy = p }
}

// trimJobHistoryOnce is one pass of the job history's retention: what may go is read
// once, and deleted a batch to a transaction, as the detail's is. Without a retention it
// reads nothing.
func (s *Server) trimJobHistoryOnce(ctx context.Context) {
	if s.historyPolicy.Retention <= 0 {
		return
	}

	limits, err := s.alloc.JobHistoryLimits(ctx, s.historyPolicy)
	if err != nil {
		s.log.Warn("could not read what the job history's retention may delete; trying again", "error", err)
		return
	}
	// SAID WHEN IT CHANGES, not every ten minutes; `billet check` says it whenever asked.
	if limits.Hold != s.historyHold {
		s.historyHold = limits.Hold
		if limits.Hold != "" {
			s.log.Warn("no old job is deleted until its usage export is confirmed; run `billet usage confirm` "+
				"after each export", "reason", limits.Hold, "confirmed_at", limits.Confirmed.ConfirmedAt)
		}
	}
	if limits.Hold != "" {
		return
	}
	if limits.CodeBuildHeld != s.historyCodeBuildHeld {
		s.historyCodeBuildHeld = limits.CodeBuildHeld
		if limits.CodeBuildHeld != "" {
			s.log.Warn("CodeBuild jobs may be kept past their history's retention until every path runners' "+
				"registrations are staged under is swept", "reason", limits.CodeBuildHeld)
		}
	}
	if !s.announceTrim(ctx, limits) {
		return
	}

	ids, err := s.alloc.TrimmableJobs(ctx, limits, historyBatchJobs*historyBatches)
	if err != nil {
		s.log.Warn("could not list jobs past their history's retention; trying again", "error", err)
		return
	}

	var total alloc.TrimmedJobs
	for start := 0; start < len(ids); start += historyBatchJobs {
		if start > 0 && !s.betweenHistoryBatches(ctx) {
			break
		}
		batch, err := s.alloc.TrimJobs(ctx, limits, ids[start:min(start+historyBatchJobs, len(ids))])
		if err != nil {
			s.log.Warn("could not delete jobs past their history's retention; trying again", "error", err)
			break
		}
		total.Jobs, total.Identities = total.Jobs+batch.Jobs, total.Identities+batch.Identities
		if batch.Jobs > 0 && (total.Oldest.IsZero() || batch.Oldest.Before(total.Oldest)) {
			total.Oldest = batch.Oldest
		}
		if batch.Newest.After(total.Newest) {
			total.Newest = batch.Newest
		}
	}
	if total.Jobs > 0 {
		s.historyRunsTrimmed = false
		s.log.Info("deleted jobs past their history's retention", "jobs", total.Jobs, "scheduler_ids", total.Identities,
			"finished_from", total.Oldest, "finished_to", total.Newest, "retention", s.historyPolicy.Retention)
	}
	// ASKED UNTIL ONE READ THEM ALL, not only after a delete: a pass stopped here would
	// otherwise leave them until another job is old enough.
	if s.historyRunsTrimmed {
		return
	}

	for range runBatches {
		// BEFORE THE FIRST TOO, which follows the last batch of jobs.
		if !s.betweenHistoryBatches(ctx) {
			return
		}
		more, err := s.alloc.TrimRunRecords(ctx, limits, runBatchRecords)
		if err != nil {
			s.log.Warn("could not delete old runs' records; trying again", "error", err)
		}
		if err != nil {
			return
		}
		if !more {
			s.historyRunsTrimmed = true
			return
		}
	}
}

// announceTrim logs, once a process and before its first delete, what the retention is
// about to delete: the figures `billet jobs retention` prints. It answers false where
// they could not be read, and then nothing is deleted this pass.
func (s *Server) announceTrim(ctx context.Context, limits alloc.JobHistoryLimits) bool {
	if s.historyAnnounced {
		return true
	}
	p, err := s.alloc.PreviewJobHistory(ctx, limits)
	if err != nil {
		s.log.Warn("could not count the jobs past their history's retention; trying again", "error", err)
		return false
	}
	if p.Jobs > 0 {
		s.historyAnnounced = true
		s.log.Info("deleting jobs past their history's retention", "jobs", p.Jobs, "finished_from", p.Oldest,
			"finished_to", p.Newest, "old_enough", p.Aged, "usage_unconfirmed", p.Unconfirmed,
			"retention", s.historyPolicy.Retention)
	}

	return true
}
