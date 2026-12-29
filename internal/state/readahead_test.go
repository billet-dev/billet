package state

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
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
		"exactly the margin":     {available: []int64{size + 128<<20}, end: readAheadWhole, bytes: size},
		"one byte short":         {available: []int64{size + 128<<20 - 1}, end: readAheadNoRoom},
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

// ONE LINE A READ, with the memory the read itself was last told and never a later answer,
// since a host close to the limit gives a different one each time it is asked (#2514).
//
//nolint:paralleltest // sets the process's own logger
func TestEachReadAheadLogsHowItEnded(t *testing.T) {
	db := openWithPages(t)
	size, ahead := ledgerPages(t, db)

	const (
		chunk   = readAheadChunk * 4096
		unknown = -1
		rest    = 20 * time.Millisecond
	)

	// THE LOG PACKAGE'S OWN OUTPUT TOO: SetDefault points it at the new handler, and does not
	// point it back for the handler Go starts with.
	previous, output, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(output)
		log.SetFlags(flags)
	})

	type line struct {
		Msg       string        `json:"msg"`
		End       string        `json:"end"`
		Read      int64         `json:"read_bytes"`
		Ledger    int64         `json:"ledger_bytes"`
		Needed    int64         `json:"needed_bytes"`
		Available any           `json:"available_bytes"`
		Took      time.Duration `json:"took"`
		Beside    bool          `json:"beside_control_plane"`
	}

	enough, short := size+128<<20, size+128<<20-1

	for name, tc := range map[string]struct {
		// told is each answer in turn, the last repeated. Where the read ends on an earlier
		// one, the last is what a second question would be told.
		told   []int64
		ended  bool
		cancel bool
		beside bool
		end    string
		read   int64
		said   any
	}{
		"whole":                   {told: []int64{enough}, end: "whole", read: size, said: float64(enough)},
		"no room":                 {told: []int64{short, enough}, end: "no-room", said: float64(short)},
		"no room on the way":      {told: []int64{enough, short, enough}, end: "no-room", read: chunk, said: float64(short)},
		"memory cannot be read":   {told: []int64{unknown, enough}, end: "no-room", said: "could not tell"},
		"nor any more on the way": {told: []int64{enough, unknown, enough}, end: "no-room", read: chunk, said: "could not tell"},
		"ended before it asked":   {told: []int64{enough}, ended: true, end: "unread", said: "could not tell"},
		"ended on the way":        {told: []int64{enough}, cancel: true, beside: true, end: "canceled", read: chunk, said: float64(enough)},
		"beside a control plane":  {told: []int64{enough}, beside: true, end: "whole", read: size, said: float64(enough)},
	} {
		var logged strings.Builder
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logged, nil)))

		ctx, cancel := context.WithCancel(t.Context())
		if tc.ended {
			cancel()
		}

		asked := 0
		read := ahead
		read.beside = tc.beside
		read.rest = func(context.Context, time.Duration) {
			time.Sleep(rest)
			if tc.cancel {
				cancel()
			}
		}
		read.available = func() (int64, bool) {
			free := tc.told[min(asked, len(tc.told)-1)]
			asked++
			if free == unknown {
				// AN ANSWER THAT WOULD BE ROOM ENOUGH, so only its being unknown stops the read.
				return enough, false
			}

			return free, true
		}

		end := read.run(ctx, db.r, size)
		cancel()

		var got line
		if err := json.Unmarshal([]byte(logged.String()), &got); err != nil {
			t.Errorf("%s: logged %q, want one line: %v", name, logged.String(), err)

			continue
		}

		if tc.beside && got.Took < rest {
			t.Errorf("%s: logged that it took %s, and it rested %s", name, got.Took, rest)
		}

		want := line{Msg: "read the ledger ahead of a check or a copy", End: tc.end, Read: tc.read,
			Ledger: size, Needed: enough, Available: tc.said, Took: got.Took, Beside: tc.beside}
		if got != want || string(end) != tc.end {
			t.Errorf("%s: ended %q and logged %+v, want %+v", name, end, got, want)
		}
	}
}

func TestAReadAheadIsBoundWhateverItsCallerAllows(t *testing.T) {
	t.Parallel()

	now := time.Now()

	for name, tc := range map[string]struct {
		deadline time.Duration
		want     time.Duration
	}{
		"no deadline":          {want: 3 * time.Minute},
		"a quarter of a short": {deadline: 80 * time.Second, want: 20 * time.Second},
		"never past three":     {deadline: time.Hour, want: 3 * time.Minute},
		"a deadline gone by":   {deadline: -time.Minute, want: -15 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			if tc.deadline != 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, now.Add(tc.deadline))
				defer cancel()
			}

			if got := readAheadBound(ctx, now).Sub(now); got != tc.want {
				t.Errorf("bound %s from now, want %s", got, tc.want)
			}
		})
	}
}

// ITS QUARTER, AND NOT ITS CALLER'S WHOLE TIME: the rest after the first chunk spends more than one and less than
// the other.
func TestAReadAheadStopsWithItsTime(t *testing.T) {
	t.Parallel()

	db := openWithPages(t)
	size, ahead := ledgerPages(t, db)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	ahead.beside = true
	ahead.rest = func(context.Context, time.Duration) { time.Sleep(5100 * time.Millisecond) }

	if end, bytes := ahead.read(ctx, db.r, size); end != readAheadNoTime || bytes != readAheadChunk*4096 {
		t.Errorf("read %d bytes and ended %q, want one chunk and %q", bytes, end, readAheadNoTime)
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

	var asked time.Time
	ahead.available = func() (int64, bool) {
		asked = time.Now()

		return 1 << 40, true
	}
	rests := 0
	ahead.beside = true
	ahead.rest = func(_ context.Context, d time.Duration) {
		rests++
		if chunk := time.Since(asked); d <= 0 || d > chunk || d < chunk/2 {
			t.Errorf("rested %s after a chunk that took %s", d, chunk)
		}
	}

	if end, _ := ahead.read(t.Context(), db.r, size); end != readAheadWhole {
		t.Fatalf("ended %q", end)
	}
	if chunks := int((size/4096 + readAheadChunk - 1) / readAheadChunk); rests != chunks {
		t.Errorf("rested %d times over %d chunks", rests, chunks)
	}
}

func TestARestIsAsLongAsAskedAndEndsWithItsCaller(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		rest := newReadAhead(true).rest

		began := time.Now()
		rest(t.Context(), time.Second)
		if took := time.Since(began); took != time.Second {
			t.Errorf("rested %s, want one second", took)
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		began = time.Now()
		rest(ctx, time.Second)
		if took := time.Since(began); took != 0 {
			t.Errorf("rested %s for a caller that had gone", took)
		}
	})
}

// readsAhead is each read-ahead made while f runs, by whether it was beside a
// control plane, each of which must have read the ledger at dir whole on a host
// with exactly the room for it. Not for a parallel test: the hooks are the process's.
func readsAhead(t *testing.T, dir string, f func()) []bool {
	t.Helper()

	was := hostMemory
	hostMemory = func() (int64, bool) { return ledgerSize(LedgerPath(dir)) + 128<<20, true }

	var reads []bool
	onReadAhead = func(end readAheadEnd, bytes int64, beside bool) {
		if end != readAheadWhole || bytes == 0 {
			t.Errorf("a read-ahead ended %q after %d bytes, want the whole ledger", end, bytes)
		}
		reads = append(reads, beside)
	}
	defer func() { onReadAhead, hostMemory = nil, was }()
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
	wantReads(t, "the control plane's open", readsAhead(t, dir, func() {
		var err error
		if db, err = Open(t.Context(), dir); err != nil {
			t.Fatal(err)
		}
	}), false)

	var admin *DB
	wantReads(t, "an operator's open", readsAhead(t, dir, func() {
		var err error
		if admin, err = OpenAdmin(t.Context(), dir); err != nil {
			t.Fatal(err)
		}
	}))

	wantReads(t, "a check beside the control plane", readsAhead(t, dir, func() {
		if err := admin.IntegrityCheck(t.Context()); err != nil {
			t.Error(err)
		}
	}), true)

	wantReads(t, "a check by the control plane's own handle", readsAhead(t, dir, func() {
		if err := db.IntegrityCheck(t.Context()); err != nil {
			t.Error(err)
		}
	}), false)

	// BEFORE WHAT IT IS FOR: a check whose context ends with the read never passes.
	ctx, cancel := context.WithCancel(t.Context())
	onReadAhead = func(readAheadEnd, int64, bool) { cancel() }
	err := admin.IntegrityCheck(ctx)
	onReadAhead = nil
	if !errors.Is(err, context.Canceled) {
		t.Errorf("a check whose read-ahead cancelled it answered %v, so the read came after it", err)
	}

	wantReads(t, "a backup's copy, beside a control plane", readsAhead(t, dir, func() {
		if err := admin.SnapshotInto(t.Context(), filepath.Join(t.TempDir(), "copy.db")); err != nil {
			t.Error(err)
		}
	}))

	wantReads(t, "the read before a stop", readsAhead(t, dir, func() { ReadLedgerAhead(t.Context(), dir) }), true)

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
	// ITS FILES ARE LET GO, each once its reader is done with it, and a drop that fails
	// changes nothing.
	was := dropFile
	defer func() { dropFile = was }()

	for name, fails := range map[string]error{"dropped": nil, "not dropped": errors.New("no such advice here")} {
		copied := filepath.Join(t.TempDir(), "stopped.db")
		var order []string
		dropFile = func(path string) error {
			order = append(order, "let go of "+path)

			return errors.Join(was(path), fails)
		}

		wantReads(t, "the copy of a stopped ledger and its check", readsAhead(t, dir, func() {
			read := onReadAhead
			onReadAhead = func(end readAheadEnd, bytes int64, beside bool) {
				read(end, bytes, beside)
				order = append(order, "read")
			}
			if err := lock.SnapshotLedger(t.Context(), copied); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}), false, false)

		want := []string{"read", "let go of " + LedgerPath(dir), "read", "let go of " + copied}
		if !slices.Equal(order, want) {
			t.Errorf("%s: the snapshot's reads went %v, want %v", name, order, want)
		}
		if err := requireRegularFile(copied); err != nil {
			t.Errorf("%s: no snapshot: %v", name, err)
		}
	}
	if err := lock.Release(); err != nil {
		t.Error(err)
	}
}

//nolint:paralleltest // sets the process's own memory reading and hook
func TestAFileIsLetGoOnlyWhereTwoDoNotFit(t *testing.T) {
	const path = "/a/ledger"
	memory, drop := hostMemory, dropFile
	defer func() { hostMemory, dropFile = memory, drop }()

	const size, next, margin = 3 << 30, 1 << 30, 128 << 20
	for name, tc := range map[string]struct {
		free  int64
		known bool
		want  bool
	}{
		"one and not both":                {free: size + next + margin - 1, known: true, want: true},
		"just the next":                   {free: next + margin, known: true, want: true},
		"both":                            {free: size + next + margin, known: true},
		"not the next, so it is not read": {free: next + margin - 1, known: true},
		"could not tell":                  {free: next + margin},
	} {
		var gone []string
		hostMemory = func() (int64, bool) { return tc.free, tc.known }
		dropFile = func(path string) error {
			gone = append(gone, path)

			return nil
		}

		letGo(path, size, next)

		var want []string
		if tc.want {
			want = []string{path}
		}
		if !slices.Equal(gone, want) {
			t.Errorf("%s: let go of %v, want %v", name, gone, want)
		}
	}
}

// THE ORDER IS WHAT MAKES A DROP SAFE AND WHOLE: the ledger's comes after its connection
// closed, since a second descriptor's close drops SQLite's locks, and the copy's after its
// fsync, since a page not on the disk yet is kept.
func TestTheSnapshotLetsGoOnlyOfWhatItIsDoneWith(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "quiescedsnapshot.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	watched := []string{"source.Close()", "letGo(path, size, copied)", "checkSnapshot(ctx, dest)",
		"fsyncFile(dest)", "fsyncDir(filepath.Dir(dest))", "letGo(dest, copied, size)"}
	var got []string
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "copyLedger" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if said := types.ExprString(call); slices.Contains(watched, said) || types.ExprString(call.Fun) == "letGo" {
					got = append(got, said)
				}
			}

			return true
		})
	}
	if !slices.Equal(got, watched) {
		t.Errorf("copyLedger goes %v, want %v", got, watched)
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

	// A FIFO in the ledger's place would hold the open, and so the stop, for ever.
	fifo := t.TempDir()
	if err := syscall.Mkfifo(LedgerPath(fifo), 0o600); err != nil {
		t.Fatal(err)
	}

	for where, unread := range map[string]bool{dir: false, t.TempDir(): true, fifo: true} {
		before, err := os.ReadDir(where)
		if err != nil {
			t.Fatal(err)
		}

		if said := ReadLedgerAhead(t.Context(), where); (said == readAheadUnread.String()) != unread {
			t.Errorf("a directory of %v answered %q, want unread = %v", before, said, unread)
		}

		after, err := os.ReadDir(where)
		if err != nil {
			t.Fatal(err)
		}
		if len(after) != len(before) {
			t.Errorf("%d files before the read and %d after it: %v", len(before), len(after), after)
		}
	}
}
