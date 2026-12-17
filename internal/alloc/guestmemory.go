package alloc

import (
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// A JOB'S GUEST MEMORY PEAK, KEPT SMALL BESIDE ITS REPORT (#1043): what a node, or the operator's backfill,
// read of a report's memory, by the rules the readers judge a report by, kept as given so `billet jobs
// rightsize` reads a small row a run. The ledger never decodes a guest report: the numbers arrive derived.

// LeaseGuestMemory is one lease's guest memory peak, for a batch the backfill writes.
type LeaseGuestMemory struct {
	LeaseID string
	Memory  GuestMemory
}

// The packed record a guest memory peak is written as (queries/jobguest.sql RecordJobGuestMemories).
const (
	packedMemoryLeaseWidth = 64
	packedMemoryCountWidth = 19
	packedMemoryRowWidth   = packedMemoryLeaseWidth + 1 + 3*packedMemoryCountWidth
)

// MaxGuestMemoryBatch is the most rows one backfill write takes, one short transaction.
const MaxGuestMemoryBatch = 256

// GuestMemoryLeaseFits says a lease id fits the record a guest memory peak is written as: printable ASCII
// with no space, at most 64 bytes, which every id the ledger makes is.
func GuestMemoryLeaseFits(id string) bool {
	if id == "" || len(id) > packedMemoryLeaseWidth {
		return false
	}
	for i := range len(id) {
		if c := id[i]; c <= ' ' || c > '~' {
			return false
		}
	}

	return true
}

// packGuestMemories is rows as the statement's fixed-width records, and their count.
func packGuestMemories(rows []LeaseGuestMemory) (string, int64, error) {
	var b strings.Builder
	b.Grow(len(rows) * packedMemoryRowWidth)

	for i := range rows {
		r := &rows[i]
		if !GuestMemoryLeaseFits(r.LeaseID) {
			return "", 0, fmt.Errorf("alloc: lease %q does not fit the ledger's record", r.LeaseID)
		}
		if err := r.Memory.Validate(); err != nil {
			return "", 0, fmt.Errorf("lease %s: %w", r.LeaseID, err)
		}

		whole := 0
		if r.Memory.KeptWhole {
			whole = 1
		}
		fmt.Fprintf(&b, "%-*s%d%0*d", packedMemoryLeaseWidth, r.LeaseID, whole, packedMemoryCountWidth,
			r.Memory.Samples)

		// NO PEAK IS SPACES, which the statement keeps as NULL: zeros would say a sample said none was used.
		if used, total, ok := r.Memory.Peak(); ok {
			fmt.Fprintf(&b, "%0*d%0*d", packedMemoryCountWidth, used, packedMemoryCountWidth, total)
		} else {
			fmt.Fprintf(&b, "%*s", 2*packedMemoryCountWidth, "")
		}
	}

	return b.String(), int64(len(rows)), nil
}

// recordGuestMemories writes rows, each kept once, in tx.
func recordGuestMemories(ctx context.Context, tx *sql.Tx, rows []LeaseGuestMemory) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}

	packed, count, err := packGuestMemories(rows)
	if err != nil {
		return 0, err
	}

	kept, err := state.WriteQueries(tx).RecordJobGuestMemories(ctx, ledgerdb.RecordJobGuestMemoriesParams{
		Packed: packed, RowCount: count,
	})
	if err != nil {
		return 0, fmt.Errorf("alloc: record guest memory peaks: %w", err)
	}

	return kept, nil
}

// RecordGuestMemories keeps a batch of guest memory peaks the backfill derived, each once, in one short
// transaction: a lease that has one already, or whose report was retired meanwhile, keeps what it has. It
// answers how many it kept.
func (a *Allocator) RecordGuestMemories(ctx context.Context, rows []LeaseGuestMemory) (int, error) {
	// NOTHING TO KEEP TAKES NO WRITER SLOT, which a serving controller may be holding.
	if len(rows) == 0 {
		return 0, nil
	}
	if len(rows) > MaxGuestMemoryBatch {
		return 0, fmt.Errorf("alloc: a batch of %d guest memory peaks is over the %d a write takes", len(rows),
			MaxGuestMemoryBatch)
	}

	var kept int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		kept, err = recordGuestMemories(ctx, tx, rows)

		return err
	})

	return int(kept), err
}

// PendingGuestMemory is a kept guest report with no memory peak beside it yet: its bytes and what its node
// counted, which the backfill judges and derives the peak from as the node would have.
type PendingGuestMemory struct {
	LeaseID       string
	Codec         int
	Data          []byte
	Accepted      int64
	FinalSeen     bool
	NodeRestarted bool
	// Unreadable says the ledger's bytes for the report are not base64, so Data is none: a row that
	// could not be read, never one that holds no report (#2160).
	Unreadable bool
}

// GuestReportsWithoutMemory reads the next limit kept guest reports in lease id order after after, in a read
// transaction of their own, and answers those with no memory peak beside them and the last lease it read,
// where the next page starts; an empty last is no report after after.
func (a *Allocator) GuestReportsWithoutMemory(ctx context.Context, after string, limit int,
) ([]PendingGuestMemory, string, error) {
	var (
		out  []PendingGuestMemory
		last string
	)

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListJobGuestReportMemoryPage(ctx,
			ledgerdb.ListJobGuestReportMemoryPageParams{AfterLease: after, MaxRows: int64(limit)})
		if err != nil {
			return fmt.Errorf("alloc: list guest reports without a memory peak: %w", err)
		}

		out = make([]PendingGuestMemory, 0, len(rows))
		for _, r := range rows {
			last = r.LeaseID
			if r.HasMemory == 1 {
				continue
			}
			// A ROW WHOSE BYTES ARE NOT BASE64 IS READ AS NO BYTES, and said unreadable, as is one stored as
			// something that decodes to nothing (the node stores an empty report as nothing at all); it keeps
			// no peak and is a reader's to judge, since refusing the page would stop every backfill at it.
			data, err := base64.StdEncoding.DecodeString(r.Data)
			if err != nil {
				data = nil
			}
			out = append(out, PendingGuestMemory{LeaseID: r.LeaseID, Codec: int(r.Codec), Data: data,
				Accepted: r.Accepted, FinalSeen: r.FinalSeen == 1, NodeRestarted: r.NodeRestarted == 1,
				Unreadable: err != nil || (r.Data != "" && len(data) == 0)})
		}

		return nil
	})

	return out, last, err
}
