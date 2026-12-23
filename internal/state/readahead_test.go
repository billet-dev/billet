package state

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// ledgerPages is how many bytes the ledger open on db holds, and a read-ahead of
// it with memory to spare.
func ledgerPages(t *testing.T, db *DB) (int64, readAhead) {
	t.Helper()

	var pages, size int64
	if err := db.r.QueryRowContext(t.Context(), `PRAGMA page_count`).Scan(&pages); err != nil {
		t.Fatal(err)
	}
	if err := db.r.QueryRowContext(t.Context(), `PRAGMA page_size`).Scan(&size); err != nil {
		t.Fatal(err)
	}

	return pages * size, readAhead{
		available: func() (int64, bool) { return 1 << 40, true },
		rest:      func(context.Context, time.Duration) { t.Error("rested with nothing beside it") },
	}
}

// openWithPages is a ledger larger than one read-ahead chunk.
func openWithPages(t *testing.T) *DB {
	t.Helper()

	db := open(t)
	if _, err := db.w.ExecContext(t.Context(), `CREATE TABLE padding (x BLOB)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.w.ExecContext(t.Context(), `INSERT INTO padding VALUES (zeroblob(9 << 20))`); err != nil {
		t.Fatal(err)
	}

	return db
}

func TestAReadAheadReadsEveryPageOnce(t *testing.T) {
	t.Parallel()

	db := openWithPages(t)
	want, ahead := ledgerPages(t, db)

	end, bytes := ahead.read(t.Context(), db.r, want)
	if end != readAheadWhole || bytes != want {
		t.Errorf("read %d bytes and ended %q, want all %d and %q", bytes, end, want, readAheadWhole)
	}

	if want <= readAheadChunk*4096 {
		t.Fatalf("the ledger is %d bytes, within one chunk, so nothing proves a second is read", want)
	}
}

func TestAReadAheadNeedsRoomForTheLedgerAndTheMargin(t *testing.T) {
	t.Parallel()

	db := openWithPages(t)
	size, ahead := ledgerPages(t, db)

	for name, tc := range map[string]struct {
		available []int64
		unknown   bool
		end       readAheadEnd
		bytes     int64
	}{
		"exactly the margin":     {available: []int64{size + readAheadMargin}, end: readAheadWhole, bytes: size},
		"one byte short":         {available: []int64{size + readAheadMargin - 1}, end: readAheadNoRoom},
		"could not be told":      {available: []int64{1 << 40}, unknown: true, end: readAheadNoRoom},
		"falls short on the way": {available: []int64{1 << 40, 0}, end: readAheadNoRoom, bytes: readAheadChunk * 4096},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			asked := 0
			ahead := ahead
			ahead.available = func() (int64, bool) {
				free := tc.available[min(asked, len(tc.available)-1)]
				asked++

				return free, !tc.unknown
			}

			end, bytes := ahead.read(t.Context(), db.r, size)
			if end != tc.end || bytes != tc.bytes {
				t.Errorf("read %d bytes and ended %q, want %d and %q", bytes, end, tc.bytes, tc.end)
			}
		})
	}
}

func TestAReadAheadStopsWithItsTime(t *testing.T) {
	t.Parallel()

	db := openWithPages(t)
	size, ahead := ledgerPages(t, db)

	within := ahead
	within.within = time.Nanosecond
	if end, bytes := within.read(t.Context(), db.r, size); end != readAheadNoTime || bytes != 0 {
		t.Errorf("past its own bound: read %d bytes and ended %q, want none and %q", bytes, end, readAheadNoTime)
	}

	// A QUARTER OF ITS CALLER'S TIME, so the check after it keeps the rest. The first
	// chunk outlasts that quarter and not the caller's deadline.
	const callers = 40 * time.Second
	ctx, cancel := context.WithTimeout(t.Context(), callers)
	defer cancel()

	shared := ahead
	shared.beside = true
	shared.within = time.Hour
	rests := 0
	shared.rest = func(context.Context, time.Duration) {
		rests++
		time.Sleep(callers/readAheadShare + 100*time.Millisecond)
	}
	if testing.Short() {
		t.Skip("waits ten seconds")
	}
	if end, _ := shared.read(ctx, db.r, size); end != readAheadNoTime || rests != 1 {
		t.Errorf("past its share: ended %q after %d rests, want %q after one", end, rests, readAheadNoTime)
	}
}

func TestAReadAheadEndsWithItsCaller(t *testing.T) {
	t.Parallel()

	db := openWithPages(t)
	size, ahead := ledgerPages(t, db)

	ctx, cancel := context.WithCancel(t.Context())
	ahead.beside = true
	ahead.rest = func(context.Context, time.Duration) { cancel() }

	if end, bytes := ahead.read(ctx, db.r, size); end != readAheadCanceled || bytes != readAheadChunk*4096 {
		t.Errorf("read %d bytes and ended %q, want one chunk and %q", bytes, end, readAheadCanceled)
	}
}

func TestAReadAheadBesideAServerRestsAsLongAsItReads(t *testing.T) {
	t.Parallel()

	db := openWithPages(t)
	size, ahead := ledgerPages(t, db)

	var rested []time.Duration
	ahead.beside = true
	ahead.rest = func(_ context.Context, d time.Duration) { rested = append(rested, d) }

	began := time.Now()
	if end, _ := ahead.read(t.Context(), db.r, size); end != readAheadWhole {
		t.Fatalf("ended %q", end)
	}
	took := time.Since(began)

	chunks := int((size/4096 + readAheadChunk - 1) / readAheadChunk)
	if len(rested) != chunks {
		t.Fatalf("rested %d times over %d chunks", len(rested), chunks)
	}

	var sum time.Duration
	for _, d := range rested {
		if d <= 0 {
			t.Errorf("rested %s after a chunk", d)
		}
		sum += d
	}
	if sum > took || sum < took/2 {
		t.Errorf("rested %s for %s of reading, want about as long", sum, took)
	}
}

// readsAhead is each read-ahead made while f runs, by whether it was beside a
// control plane. Not for a parallel test: the hook is the process's.
func readsAhead(t *testing.T, f func()) []bool {
	t.Helper()

	var reads []bool
	onReadAhead = func(_ readAheadEnd, _ int64, beside bool) { reads = append(reads, beside) }
	defer func() { onReadAhead = nil }()
	f()

	return reads
}

func wantReads(t *testing.T, what string, got []bool, want ...bool) {
	t.Helper()

	if len(got) != len(want) {
		t.Errorf("%s read ahead %d times, want %d", what, len(got), len(want))

		return
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s: read %d beside a control plane = %v, want %v", what, i, got[i], want[i])
		}
	}
}

//nolint:paralleltest // sets the process's own read-ahead hook
func TestWhoReadsALedgerAhead(t *testing.T) {
	dir := seededDir(t)

	var db *DB
	wantReads(t, "the control plane's open", readsAhead(t, func() {
		var err error
		if db, err = Open(t.Context(), dir); err != nil {
			t.Fatal(err)
		}
	}), false)

	var admin *DB
	wantReads(t, "an operator's open", readsAhead(t, func() {
		var err error
		if admin, err = OpenAdmin(t.Context(), dir); err != nil {
			t.Fatal(err)
		}
	}))

	wantReads(t, "a check beside the control plane", readsAhead(t, func() {
		if err := admin.IntegrityCheck(t.Context()); err != nil {
			t.Error(err)
		}
	}), true)

	wantReads(t, "a check by the control plane's own handle", readsAhead(t, func() {
		if err := db.IntegrityCheck(t.Context()); err != nil {
			t.Error(err)
		}
	}), false)

	// BEFORE THE COPY BEGINS, or it holds the writer while the disk is waited for.
	dest := filepath.Join(t.TempDir(), "copy.db")
	var early []bool
	onReadAhead = func(_ readAheadEnd, _ int64, beside bool) {
		_, err := os.Lstat(dest)
		early = append(early, beside && errors.Is(err, os.ErrNotExist))
	}
	err := admin.SnapshotInto(t.Context(), dest)
	onReadAhead = nil
	if err != nil {
		t.Fatal(err)
	}
	wantReads(t, "a backup's copy, before it began", early, true)

	// THE LEDGER A SERVER IS SERVING, through the open an upgrade makes: the end is no-room where memory cannot
	// be told, and never unread.
	var before []bool
	onReadAhead = func(end readAheadEnd, _ int64, beside bool) {
		before = append(before, beside && end != readAheadUnread)
	}
	ReadLedgerAhead(t.Context(), dir)
	onReadAhead = nil
	wantReads(t, "the read before a stop", before, true)

	if err := errors.Join(admin.Close(), db.Close()); err != nil {
		t.Fatal(err)
	}

	if _, err := WriteMaintenanceFence(dir, "test"); err != nil {
		t.Fatal(err)
	}
	lock, err := LockStateDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	wantReads(t, "the copy of a stopped ledger and its check", readsAhead(t, func() {
		if err := lock.SnapshotLedger(t.Context(), filepath.Join(t.TempDir(), "stopped.db")); err != nil {
			t.Error(err)
		}
	}), false, false)
	if err := lock.Release(); err != nil {
		t.Error(err)
	}
}

// A stopped ledger is given no write-ahead log, which would be root's where the
// upgrade asks, and an absent one is not made.
func TestReadingAheadCreatesNothing(t *testing.T) {
	t.Parallel()

	dir := seededDir(t)
	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	for _, where := range []string{dir, t.TempDir()} {
		before, err := os.ReadDir(where)
		if err != nil {
			t.Fatal(err)
		}

		ReadLedgerAhead(t.Context(), where)

		after, err := os.ReadDir(where)
		if err != nil {
			t.Fatal(err)
		}
		if len(after) != len(before) {
			t.Errorf("%d files before the read and %d after it: %v", len(before), len(after), after)
		}
	}
}
