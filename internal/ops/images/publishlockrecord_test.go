package images

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/store/ceph"
)

// THE CEPH STORE IS THE REMOVER the pull asserts, or a pull would record and sweep nothing.
var _ publishLockRemover = (*ceph.Client)(nil)

const (
	deadCookie = "billet-import-deadhost-41-0123456789abcdef-1796000000"
	liveCookie = "billet-import-livehost-42-fedcba9876543210-1796000001"
)

// removerOf is a store that removes dead publish locks, answering err for each.
type removerOf struct {
	err     error
	removed []string
	r       *ceph.PublishLockRecorder
}

func (s *removerOf) RecordPublishLocks(r ceph.PublishLockRecorder) { s.r = &r }

func (s *removerOf) RemoveDeadPublishLock(_ context.Context, cookie string) (bool, error) {
	s.removed = append(s.removed, cookie)

	return s.err == nil, s.err
}

func writeRecord(t *testing.T, staging, pull, cookie string) string {
	t.Helper()

	path := filepath.Join(staging, pull+pullPublishLockSuffix)
	if err := os.WriteFile(path, []byte(cookie), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

// A KILLED PULL'S PUBLISH LOCK IS REMOVED BY ITS RECORD ONCE ITS PULL IS PROVED GONE (#1536):
// one whose pull's lock is gone or free; never one whose pull holds its lock, never a record that
// is no publisher's cookie, and a record whose lock could not be removed is kept for the next pull.
func TestAKilledPullsPublishLockIsRemovedOnceItsPullIsProvedGone(t *testing.T) {
	t.Parallel()

	staging := t.TempDir()

	// GONE: no lock beside it at all.
	dead := writeRecord(t, staging, "pull-dead", deadCookie)

	// FREE: its lock is there and nobody holds it.
	freed := writeRecord(t, staging, "pull-freed", "billet-import-freedhost-43-00112233445566aa-1796000002")
	if err := os.WriteFile(filepath.Join(staging, "pull-freed"+pullHeldSuffix), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// LIVE: its lock held, as a running pull holds it.
	live := writeRecord(t, staging, "pull-live", liveCookie)

	held, err := os.OpenFile(filepath.Join(staging, "pull-live"+pullHeldSuffix), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })

	if err := unix.Flock(int(held.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	// NOT A COOKIE: kept, and never asked of the cluster.
	junk := writeRecord(t, staging, "pull-junk", "billet-build-somehost-9")

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out}
	store := &removerOf{}

	sweepDeadPublishLocks(t.Context(), env, staging, store)

	slices.Sort(store.removed)
	if want := []string{deadCookie, "billet-import-freedhost-43-00112233445566aa-1796000002"}; !slices.Equal(store.removed, want) {
		t.Errorf("removed %q, want the gone and the freed pulls' locks alone", store.removed)
	}

	for path, want := range map[string]bool{dead: false, freed: false, live: true, junk: true} {
		if _, err := os.Lstat(path); (err == nil) != want {
			t.Errorf("%s is there %t, want %t", filepath.Base(path), err == nil, want)
		}
	}

	// A LOCK THAT COULD NOT BE REMOVED KEEPS ITS RECORD, for the next pull.
	again := t.TempDir()
	kept := writeRecord(t, again, "pull-dead", deadCookie)
	failing := &removerOf{err: errors.New("the cluster did not answer")}

	sweepDeadPublishLocks(t.Context(), env, again, failing)

	if _, err := os.Lstat(kept); err != nil || !strings.Contains(out.String(), "asked again by the next pull") {
		t.Errorf("a record whose lock could not be removed: %v, said %q; want it kept and said", err, out.String())
	}
}

// A PULL RECORDS EACH PUBLISH LOCK BESIDE ITS STAGING AND FORGETS ONLY ITS OWN (#1536).
func TestAPullRecordsItsPublishLockBesideItsStaging(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "pull-123")
	store := &removerOf{}

	recordPublishLocksBeside(store, dir)

	if store.r == nil {
		t.Fatal("the store was given no recorder")
	}

	if err := store.r.Record(liveCookie); err != nil {
		t.Fatalf("Record: %v", err)
	}

	if got, err := readPublishLockRecord(dir + pullPublishLockSuffix); err != nil || got != liveCookie {
		t.Fatalf("the record reads %q, %v; want the cookie", got, err)
	}

	store.r.Forget(deadCookie)

	if _, err := os.Lstat(dir + pullPublishLockSuffix); err != nil {
		t.Fatal("forgetting another cookie removed this pull's record")
	}

	store.r.Forget(liveCookie)

	if _, err := os.Lstat(dir + pullPublishLockSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("forgetting its own cookie left the record: %v", err)
	}
}

// THE PULL ITSELF SWEEPS A DEAD PULL'S LOCK BEFORE IT IMPORTS, AND RECORDS ITS OWN BESIDE ITS
// STAGING (#1536): the mechanism, through cmdImagesPull.
func TestAPullSweepsADeadPullsLockBeforeItImports(t *testing.T) {
	f := newPullFixture(t)

	if err := os.MkdirAll(f.staging, 0o700); err != nil {
		t.Fatal(err)
	}

	dead := writeRecord(t, f.staging, "pull-killed", deadCookie)

	var swept []string

	f.publisher.onImport = func() {
		f.publisher.mu.Lock()
		swept = slices.Clone(f.publisher.deadRemoved)
		recorder := f.publisher.recorder
		f.publisher.mu.Unlock()

		if recorder == nil {
			t.Error("the pull imported with no recorder for its publish lock")

			return
		}

		if err := recorder.Record(liveCookie); err != nil {
			t.Errorf("Record: %v", err)
		}

		records, _ := filepath.Glob(filepath.Join(f.staging, pullDirPattern+pullPublishLockSuffix))
		if len(records) != 1 || filepath.Base(records[0]) == filepath.Base(dead) {
			t.Errorf("the import's records are %q, want this pull's own beside its staging", records)
		}
	}

	if err := f.pull(t); err != nil {
		t.Fatalf("pull: %v", err)
	}

	if !slices.Equal(swept, []string{deadCookie}) {
		t.Errorf("before the import the pull had removed %q, want the dead pull's lock", swept)
	}

	if _, err := os.Lstat(dead); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the dead pull's record is still there: %v", err)
	}
}
