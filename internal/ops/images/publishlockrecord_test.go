package images

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/store/ceph"
)

// THE CEPH STORE IS THE REMOVER a pull sweeps with.
var _ publishLockRemover = (*ceph.Client)(nil)

const (
	deadCookie = "billet-import-deadhost-41-0123456789abcdef-1796000000"
	liveCookie = "billet-import-livehost-42-fedcba9876543210-1796000001"
)

// removerOf is a store that removes dead publish locks, answering err for each.
type removerOf struct {
	err     error
	removed []string
	wrote   map[string][]string
}

func (s *removerOf) RemoveDeadPublishLock(_ context.Context, cookie string, wrote []string) (bool, error) {
	s.removed = append(s.removed, cookie)
	if s.wrote == nil {
		s.wrote = map[string][]string{}
	}
	s.wrote[cookie] = wrote

	return s.err == nil, s.err
}

func writeRecord(t *testing.T, dir, name string, rec publishLockRecord) string {
	t.Helper()

	body, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

// A KILLED PROCESS'S PUBLISH LOCK IS REMOVED BY ITS RECORD ONCE THE PROCESS IS PROVED GONE (#1536),
// with the heads it recorded writing: one whose lock is gone or free; never one whose process holds
// its lock, never a record that is no publisher's, and a record whose lock could not be removed is
// kept for the next process; a process's lock left free goes once swept.
func TestAKilledProcesssPublishLockIsRemovedOnceItIsProvedGone(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	// GONE: no lock beside it at all.
	dead := writeRecord(t, dir, "pull-dead.1.record", publishLockRecord{Cookie: deadCookie, Wrote: []string{"ubuntu-2404-x64"}})

	// FREE: its lock is there and nobody holds it.
	const freedCookie = "billet-import-freedhost-43-00112233445566aa-1796000002"
	freed := writeRecord(t, dir, "pull-freed.1.record", publishLockRecord{Cookie: freedCookie})
	freedHeld := filepath.Join(dir, "pull-freed"+pullHeldSuffix)
	if err := os.WriteFile(freedHeld, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// LIVE: its lock held, as a running process holds it.
	live := writeRecord(t, dir, "pull-live.1.record", publishLockRecord{Cookie: liveCookie})
	liveHeld := filepath.Join(dir, "pull-live"+pullHeldSuffix)

	held, err := os.OpenFile(liveHeld, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })

	if err := unix.Flock(int(held.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	// NOT A COOKIE, or a head no import could map: kept, and never asked of the cluster.
	junk := writeRecord(t, dir, "pull-junk.1.record", publishLockRecord{Cookie: "billet-build-somehost-9"})
	badHead := writeRecord(t, dir, "pull-bad.1.record", publishLockRecord{Cookie: deadCookie, Wrote: []string{"pool/other"}})

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out}
	store := &removerOf{}

	sweepDeadPublishLocks(t.Context(), env, dir, store)

	slices.Sort(store.removed)
	if want := []string{deadCookie, freedCookie}; !slices.Equal(store.removed, want) {
		t.Errorf("removed %q, want the gone and the freed processes' locks alone", store.removed)
	}

	if !slices.Equal(store.wrote[deadCookie], []string{"ubuntu-2404-x64"}) {
		t.Errorf("the dead process's lock was removed knowing it wrote %q, want its head", store.wrote[deadCookie])
	}

	for path, want := range map[string]bool{
		dead: false, freed: false, freedHeld: false, live: true, liveHeld: true, junk: true, badHead: true,
	} {
		if _, err := os.Lstat(path); (err == nil) != want {
			t.Errorf("%s is there %t, want %t", filepath.Base(path), err == nil, want)
		}
	}

	// A LOCK THAT COULD NOT BE REMOVED KEEPS ITS RECORD, for the next process.
	again := t.TempDir()
	kept := writeRecord(t, again, "pull-dead.1.record", publishLockRecord{Cookie: deadCookie})
	failing := &removerOf{err: errors.New("the cluster did not answer")}

	sweepDeadPublishLocks(t.Context(), env, again, failing)

	if _, err := os.Lstat(kept); err != nil || !strings.Contains(out.String(), "asked again by the next pull") {
		t.Errorf("a record whose lock could not be removed: %v, said %q; want it kept and said", err, out.String())
	}
}

// A PROCESS'S RECORDS ARE ONE A LOCK, NAMED BESIDE THE LOCK IT HOLDS (#1536): each lock it takes,
// the heads written under it, and gone once forgotten; another lock's record is left alone, and a
// cookie that is no publisher's is refused.
func TestAProcessRecordsEachPublishLockBesideItsOwnLock(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	w := &recordWriter{base: filepath.Join(dir, "pull-123"), paths: map[string]string{}, records: map[string]*publishLockRecord{}}

	if err := w.record(deadCookie); err != nil {
		t.Fatalf("record: %v", err)
	}

	if err := w.record(liveCookie); err != nil {
		t.Fatalf("record: %v", err)
	}

	if err := w.wrote(liveCookie, "ubuntu-2404-x64"); err != nil {
		t.Fatalf("wrote: %v", err)
	}

	first, second := filepath.Join(dir, "pull-123.1.record"), filepath.Join(dir, "pull-123.2.record")

	if rec, err := readPublishLockRecord(second); err != nil || rec.Cookie != liveCookie ||
		!slices.Equal(rec.Wrote, []string{"ubuntu-2404-x64"}) {
		t.Fatalf("the second lock's record reads %+v, %v; want its cookie and its head", rec, err)
	}

	w.forget(liveCookie)

	if _, err := os.Lstat(second); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("forgetting a lock left its record: %v", err)
	}

	if rec, err := readPublishLockRecord(first); err != nil || rec.Cookie != deadCookie {
		t.Errorf("forgetting one lock touched another's record: %+v, %v", rec, err)
	}

	if err := w.record("billet-build-somehost-9"); err == nil {
		t.Error("a cookie that is no publisher's was recorded")
	}

	if err := w.wrote("billet-import-unknownhost-1-0000000000000000-1", "x"); err == nil {
		t.Error("a head was recorded under a lock this process never recorded")
	}
}

// A PROCESS HOLDS ITS RECORDS ONCE, AND GIVES THEM BACK (#1536): the process recorder installed with
// a lock held beside its records, a second hold of the same process a no-op, and both gone once
// released. Not parallel: the recorder is the process's.
func TestAProcessHoldsItsPublishLockRecordsOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "publish-locks")

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out}

	release := holdPublishLockRecords(env, dir)

	helds, _ := filepath.Glob(filepath.Join(dir, pullDirPattern+pullHeldSuffix))
	if !ceph.RecordingProcessPublishLocks() || len(helds) != 1 || pullGone(helds[0]) {
		t.Fatalf("after a hold: recording %v, locks %q; want one held", ceph.RecordingProcessPublishLocks(), helds)
	}

	again := holdPublishLockRecords(env, filepath.Join(t.TempDir(), "elsewhere"))
	again()

	if !ceph.RecordingProcessPublishLocks() {
		t.Fatal("a second hold's release gave back the first's records")
	}

	release()

	if ceph.RecordingProcessPublishLocks() {
		t.Error("the records are still the process's after their release")
	}

	if _, err := os.Lstat(helds[0]); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the process's lock is still there: %v", err)
	}
}

// THE PULL ITSELF SWEEPS A DEAD PROCESS'S LOCK BEFORE IT IMPORTS, AND RECORDS ITS OWN (#1536): the
// mechanism, through cmdImagesPull. Not parallel: the recorder is the process's.
func TestAPullSweepsADeadProcesssLockBeforeItImports(t *testing.T) {
	f := newPullFixture(t)

	cfg, err := config.Load(f.cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	dir := publishLockRecordsDir(cfg)

	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	dead := writeRecord(t, dir, "pull-killed.1.record", publishLockRecord{Cookie: deadCookie})

	var swept []string

	recording := false

	f.publisher.onImport = func() {
		f.publisher.mu.Lock()
		swept = slices.Clone(f.publisher.deadRemoved)
		f.publisher.mu.Unlock()

		recording = ceph.RecordingProcessPublishLocks()
	}

	if err := f.pull(t); err != nil {
		t.Fatalf("pull: %v", err)
	}

	if !slices.Equal(swept, []string{deadCookie}) {
		t.Errorf("before the import the pull had removed %q, want the dead process's lock", swept)
	}

	if !recording {
		t.Error("the pull imported with no recorder for its publish locks")
	}

	if _, err := os.Lstat(dead); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the dead process's record is still there: %v", err)
	}

	if ceph.RecordingProcessPublishLocks() {
		t.Error("the pull's records were not given back when it returned")
	}
}
