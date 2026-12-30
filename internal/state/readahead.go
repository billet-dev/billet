package state

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/billet-dev/billet/internal/hostmem"
)

// READING A LEDGER AHEAD (#2514). A quick_check and a VACUUM INTO walk the
// ledger's trees, so on a ledger that is not in memory they ask the disk for one
// page at a time, in no order a disk can help with: a 1.1 GB ledger on a
// t4g.small's gp3 volume was read at 1,840 small reads a second and took one to
// three minutes, and a host upgrade does it five times (2026-12-23). The same
// file read in order is limited by the disk's throughput, and the walk after it
// finds every page in memory.
//
// IT DECIDES NOTHING. It answers no verdict and reports no failure: whatever it
// could not read, the check or the copy after it reads as it always did.
//
// THROUGH THE HANDLE'S OWN CONNECTION, never a second descriptor on the file:
// POSIX drops every lock a process holds on a file when any descriptor it has on
// it closes, SQLite's own among them.

const (
	// readAheadChunk is what one statement reads, in pages: 4 MiB of a ledger's
	// 4 KiB pages, between which memory, the bound and the caller are asked again.
	readAheadChunk = 1024

	// readAheadMargin is what must stay available beside the whole ledger for it to
	// be read ahead: room for the server, and what else runs there, to grow in. The
	// server's own memory is in use already and so is never counted as available.
	readAheadMargin = 128 << 20

	// readAheadShare is the part of its caller's remaining time a read may take, so
	// a slow disk leaves the check after it most of its bound.
	readAheadShare = 4

	// readAheadWithin is the longest any read may take, whatever its caller allows: a
	// backup names no deadline, and the unit it runs in has one it cannot see.
	readAheadWithin = 3 * time.Minute
)

// readAheadEnd is how one read ended, which only a test, a report and the log look at.
type readAheadEnd string

const (
	readAheadWhole    readAheadEnd = "whole"
	readAheadNoRoom   readAheadEnd = "no-room"
	readAheadNoTime   readAheadEnd = "no-time"
	readAheadUnread   readAheadEnd = "unread"
	readAheadCanceled readAheadEnd = "canceled"
)

// readAhead is one read of a ledger's pages in order.
type readAhead struct {
	// beside is set where a control plane may be using the same disk: the read then
	// rests after each chunk for as long as the chunk took, which leaves it at least
	// half of the disk's time.
	beside bool

	// available is the memory this host can still give, and false where it cannot
	// be told.
	available func() (int64, bool)

	rest func(context.Context, time.Duration)
}

// hostMemory is the memory this host can still give. A variable so a test can say
// it, on a host that cannot.
var hostMemory = func() (int64, bool) { return hostmem.Available(hostmem.MeminfoPath) }

func newReadAhead(beside bool) readAhead {
	return readAhead{
		beside:    beside,
		available: hostMemory,
		rest:      restFor,
	}
}

func restFor(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// readAheadBound is when a read begun now, for a caller whose context is ctx, stops.
func readAheadBound(ctx context.Context, now time.Time) time.Time {
	within := readAheadWithin
	if deadline, ok := ctx.Deadline(); ok {
		within = min(within, deadline.Sub(now)/readAheadShare)
	}

	return now.Add(within)
}

// onReadAhead observes each read's end, beside what it read and whether it paced itself. Nil in
// production; a test sets it to prove who reads ahead.
var onReadAhead func(end readAheadEnd, bytes int64, beside bool)

// ReadAheadLogged is the message each read's end is logged under. A host upgrade finds a
// candidate's lines by it, from a release that can be newer than its own, so the words do
// not change.
const ReadAheadLogged = "read the ledger ahead of a check or a copy"

// run reads the ledger q is open on, of size bytes, and logs how that ended.
func (r readAhead) run(ctx context.Context, q Querier, size int64) readAheadEnd {
	// WHAT THE READ ITSELF WAS LAST TOLD, which is what decided it: asked again for the
	// log, a host this close to the limit can answer something else.
	var free any = "could not tell"
	asked := r
	asked.available = func() (int64, bool) {
		available, ok := r.available()
		if free = "could not tell"; ok {
			free = available
		}

		return available, ok
	}

	began := time.Now()
	end, bytes := asked.read(ctx, q, size)

	slog.Default().Info(ReadAheadLogged, "end", string(end),
		"read_bytes", bytes, "ledger_bytes", size, "needed_bytes", size+readAheadMargin, "available_bytes", free,
		"took", time.Since(began).Round(time.Millisecond), "beside_control_plane", r.beside)

	if onReadAhead != nil {
		onReadAhead(end, bytes, r.beside)
	}

	return end
}

func (r readAhead) read(ctx context.Context, q Querier, size int64) (readAheadEnd, int64) {
	bound := readAheadBound(ctx, time.Now())

	var pages, bytes int64
	//billet:ignore rawsql // a pragma is not a query; sqlc has no catalogue entry for one
	if err := q.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages); err != nil {
		return readAheadUnread, bytes
	}

	for first := int64(1); first <= pages; first += readAheadChunk {
		// ASKED BEFORE EVERY CHUNK, and of the whole ledger each time: what is read
		// already sits in the page cache, which the kernel counts as available.
		if free, ok := r.available(); !ok || free-size < readAheadMargin {
			return readAheadNoRoom, bytes
		}

		if time.Now().After(bound) {
			return readAheadNoTime, bytes
		}

		began := time.Now()

		var read sql.NullInt64
		//billet:ignore rawsql // sqlite_dbpage is a virtual table of SQLite's own, which sqlc's catalogue does not hold
		err := q.QueryRowContext(ctx, `WITH RECURSIVE wanted(page) AS (
  SELECT ?1 UNION ALL SELECT page + 1 FROM wanted WHERE page < ?2)
SELECT sum(length(p.data)) FROM wanted CROSS JOIN sqlite_dbpage AS p WHERE p.pgno = wanted.page`,
			first, min(first+readAheadChunk-1, pages)).Scan(&read)

		switch {
		case ctx.Err() != nil:
			return readAheadCanceled, bytes
		case err != nil:
			return readAheadUnread, bytes
		}

		bytes += read.Int64

		if r.beside {
			r.rest(ctx, time.Since(began))
		}
	}

	return readAheadWhole, bytes
}

// dropFile is dropCached. A variable so a test can say what it was given, and fail it.
var dropFile = dropCached

// letGo drops path, of size bytes, whose reader is done with it, from this host's memory
// where memory has room for the next file read, of next bytes, and not for both.
//
// A ledger is read twice for its copy, once in order and once by the copy, which keeps its
// pages longer than those of the copy, read once so far: the copy's own pages were evicted
// first, and its check was nearly as slow as one with nothing read ahead (2026-12-23,
// Linux 7.0). A ledger dropped is read again by the migration, in order.
//
// ONLY ON A FILE THIS PROCESS HAS NO CONNECTION TO: closing its descriptor drops every
// POSIX lock the process holds on the file. Like the read, it decides nothing.
func letGo(path string, size, next int64) {
	free, ok := hostMemory()
	if !ok || free-next < readAheadMargin || free-size-next >= readAheadMargin {
		return
	}

	//nolint:errcheck // what was not dropped only leaves the next read as slow as it was
	dropFile(path)
}

// ReadLedgerAhead reads the SQLite ledger in stateDir into this host's memory,
// beside the control plane that is serving it, and says in a few words what came
// of it. A host upgrade asks before it stops that control plane, so the reads the
// stopped steps make find the ledger in memory.
//
// IMMUTABLE, so it takes no lock and creates nothing. A read-only open of a ledger
// nothing serves makes the write-ahead log and shared memory SQLite wants beside
// it (measured 2026-12-23), and an upgrade's would be root's, which the server
// could not then open. What such an open reads beside a writer may be torn, and
// nothing here looks at it.
func ReadLedgerAhead(ctx context.Context, stateDir string) string {
	path := LedgerPath(stateDir)
	if err := requireRegularFile(path); err != nil {
		return readAheadUnread.String()
	}

	db, err := sql.Open("sqlite", dsnWith(path, map[string]string{"mode": "ro", "immutable": "1"}, "query_only(ON)"))
	if err != nil {
		return readAheadUnread.String()
	}

	db.SetMaxOpenConns(1)

	end := newReadAhead(true).run(ctx, db, ledgerSize(path))
	if err := db.Close(); err != nil && end == readAheadWhole {
		end = readAheadUnread
	}

	return end.String()
}

func (e readAheadEnd) String() string {
	switch e {
	case readAheadWhole:
		return "read into memory"
	case readAheadNoRoom:
		return "not read ahead: this host's memory cannot hold it with room to spare, or cannot be read"
	case readAheadNoTime:
		return "read ahead in part: the disk is slow"
	case readAheadCanceled:
		return "not read ahead: stopped"
	case readAheadUnread:
	}

	return "not read ahead: it could not be read"
}
