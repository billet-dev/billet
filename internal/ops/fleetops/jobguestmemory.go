package fleetops

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/guestreport"
)

// guestMemoryReadPage is how many kept guest reports the backfill reads in one read transaction: the most
// one write keeps, so a page is one short write.
const guestMemoryReadPage = alloc.MaxGuestMemoryBatch

// guestMemoryStore is what the backfill reads from and writes to: the ledger, through the allocator.
type guestMemoryStore interface {
	GuestReportsWithoutMemory(ctx context.Context, after string, limit int) ([]alloc.PendingGuestMemory, string,
		error)
	RecordGuestMemories(ctx context.Context, rows []alloc.LeaseGuestMemory) (int, error)
}

// cmdJobsGuestMemory is `billet jobs guest-memory backfill` (#1043): the memory peak of every guest report
// kept before its node derived one (wire 123), derived here by the node's own rules from the bytes the
// ledger kept, so `billet jobs rightsize` reads a small row for those runs too.
func cmdJobsGuestMemory(ctx context.Context, env cli.Env, args []string) error {
	const usage = "usage: billet jobs guest-memory backfill [--config PATH]"
	if len(args) == 0 || args[0] != "backfill" {
		return errors.New(usage)
	}

	fs := cli.NewFlagSet("billet jobs guest-memory backfill", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	if err := cli.ParseWithArgs(fs, args[1:], 0); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(usage)
	}

	a, closeDB, err := ControlPlaneAllocator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	return backfillGuestMemory(ctx, a, env.Stdout)
}

// backfillGuestMemory derives and keeps the memory peak of every kept guest report without one, a page a
// read and a short write, in lease id order. It resumes where any earlier run stopped, since a report with
// a peak is never read again, and a report recorded meanwhile has its own from its node or is read by a
// later run. A row that holds no report (a guest that sent nothing the node kept, which the node records
// as a row all the same, #2160), a report whose bytes do not decode, and one whose lease id the record
// cannot hold are each left without one, which a reader judges itself, and counted apart.
func backfillGuestMemory(ctx context.Context, store guestMemoryStore, out io.Writer) error {
	var (
		after                     string
		read, kept, empty, unread int
	)

	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("billet jobs guest-memory backfill: stopped after %d reports, %d kept: %w", read,
				kept, err)
		}

		page, last, err := store.GuestReportsWithoutMemory(ctx, after, guestMemoryReadPage)
		if err != nil {
			return fmt.Errorf("billet jobs guest-memory backfill: after %d reports, %d kept: %w", read, kept, err)
		}
		if last == "" {
			break
		}

		rows := make([]alloc.LeaseGuestMemory, 0, len(page))
		for i := range page {
			p := &page[i]

			// NOTHING TO DECODE IS NOT A REPORT THAT FAILED TO: the guest said nothing the node kept. A row
			// the ledger could not read back is no such row, though its bytes are none too.
			if len(p.Data) == 0 && !p.Unreadable {
				empty++

				continue
			}

			memory, ok := derivedGuestMemory(p)
			if !ok || !alloc.GuestMemoryLeaseFits(p.LeaseID) {
				unread++

				continue
			}
			rows = append(rows, alloc.LeaseGuestMemory{LeaseID: p.LeaseID, Memory: memory})
		}
		read += len(page)
		after = last

		n, err := store.RecordGuestMemories(ctx, rows)
		if err != nil {
			return fmt.Errorf("billet jobs guest-memory backfill: after %d reports, %d kept: %w", read, kept, err)
		}
		kept += n
	}

	fmt.Fprintf(out, "read %d guest reports without a memory peak; kept %d", read, kept)
	if empty > 0 {
		fmt.Fprintf(out, "; %d held no report (the guest sent nothing the node kept) and keep none", empty)
	}
	if unread > 0 {
		fmt.Fprintf(out, "; %d could not be read (no bytes this build decodes, or a lease id the ledger's "+
			"record cannot hold) and keep none", unread)
	}
	fmt.Fprintln(out)

	return nil
}

// derivedGuestMemory is a kept report's memory peak as its node would have derived it (node guestMemoryOf),
// and false for a report whose bytes are none or do not decode.
func derivedGuestMemory(p *alloc.PendingGuestMemory) (alloc.GuestMemory, bool) {
	if p.Codec != alloc.GuestReportCodec {
		return alloc.GuestMemory{}, false
	}

	m, ok := guestreport.DecodeMemory(p.Data, p.Accepted, p.FinalSeen, p.NodeRestarted)
	if !ok {
		return alloc.GuestMemory{}, false
	}
	out := alloc.GuestMemory{KeptWhole: m.KeptWhole, Samples: m.Samples}
	if m.HasPeak {
		out.PeakUsedBytes, out.PeakTotalBytes = m.Peak.UsedBytes, m.Peak.TotalBytes
	}

	return out, true
}
