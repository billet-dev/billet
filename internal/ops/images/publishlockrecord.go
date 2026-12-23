package images

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/regularfile"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// A KILLED PUBLISHER'S PUBLISH LOCK (#1536). A process killed while it holds the cluster's
// publish lock leaves it held under its cookie, and every publisher then refuses for
// ceph.StaleLockAfter (six hours). So each process that publishes records, under the node's
// state directory (which outlives a unit's private /tmp and a sideload's staging), the cookie it
// takes the lock under and the heads it maps for writing, beside a lock file it holds for as
// long as it runs; a later process that proves it gone (that lock free or removed) unmaps those
// heads and removes the publish lock by that cookie, and only if the cluster still holds it
// under it.
const (
	publishLockRecordDir = "publish-locks"
	// publishLockRecordSuffix ends a record that names its lock's store, and legacyRecordSuffix one of a
	// billet that wrote none, whose sweep takes every record of that name and would forget one of another
	// store's (#2394).
	publishLockRecordSuffix = ".record-v2"
	legacyRecordSuffix      = ".record"

	// publishLockSweepLock is held for the whole of a sweep, so no other sweep frees a dead
	// cookie's lock between this one reading it held and its own unmap and removal. A publisher
	// may still break the same lock once it is past ceph.StaleLockAfter with its heartbeat still;
	// an unmap of a head it then maps is refused busy once it holds the device open, which keeps
	// the lock.
	publishLockSweepLock = "sweep.lock"

	// youngRecordGrace is how long a record naming no head is kept though the cluster holds no
	// lock under it: its add's answer may have been lost, and an add the cluster has not yet
	// carried out lands later than it was asked (a bound well past rbd's own).
	youngRecordGrace = time.Hour

	// maxPublishLockRecord bounds a record read: a cookie and a few image names are far
	// shorter.
	maxPublishLockRecord = 4 << 10
)

// publishLockRecord is one lock a process took, as it recorded it.
type publishLockRecord struct {
	Cookie string `json:"cookie"`
	// Store is the store the lock is in, "" in a record of a billet that wrote none.
	Store string   `json:"store,omitempty"`
	Wrote []string `json:"wrote,omitempty"`
}

// publishLockRecordsDir is where a node's publishers keep their records.
func publishLockRecordsDir(cfg *config.Config) string {
	return filepath.Join(cfg.Node.StateDir, publishLockRecordDir)
}

// recordHolds counts this process's holds of its records, which are given back with the last.
var recordHolds struct {
	sync.Mutex
	n       int
	release func()
}

// holdPublishLockRecords has every publish lock this process takes recorded under dir, beside a
// lock it holds until the last of the process's holds is released; a hold while another is held
// shares it. A hold must outlive every publish lock taken under it: once the last is released,
// a lock still held reads as its process gone. A directory that cannot be made or held is said and records nothing, which is how a
// pull ran before.
func holdPublishLockRecords(env cli.Env, dir string) func() {
	recordHolds.Lock()
	defer recordHolds.Unlock()

	if recordHolds.n == 0 {
		recordHolds.release = startPublishLockRecords(env, dir)
	}

	recordHolds.n++

	var once sync.Once

	return func() {
		once.Do(func() {
			recordHolds.Lock()
			defer recordHolds.Unlock()

			recordHolds.n--
			if recordHolds.n == 0 {
				recordHolds.release()
				recordHolds.release = nil
			}
		})
	}
}

// startPublishLockRecords installs the process's recorder under dir, answering how to give it
// back.
func startPublishLockRecords(env cli.Env, dir string) func() {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintf(env.Stdout, "warning: the publish locks this process takes are not recorded, so one it "+
			"leaves if it is killed holds every publisher off for %s: %v\n", ceph.StaleLockAfter, err)

		return func() {}
	}

	held, err := holdPullLock(dir)
	if err != nil {
		fmt.Fprintf(env.Stdout, "warning: the publish locks this process takes are not recorded, so one it "+
			"leaves if it is killed holds every publisher off for %s: %v\n", ceph.StaleLockAfter, err)

		return func() {}
	}

	r := &recordWriter{base: strings.TrimSuffix(held.Name(), pullHeldSuffix), warn: env.Stdout,
		paths: map[string]string{}, records: map[string]*publishLockRecord{}}

	ceph.RecordProcessPublishLocks(&ceph.PublishLockRecorder{Record: r.record, Wrote: r.wrote, Forget: r.forget})

	return func() {
		ceph.RecordProcessPublishLocks(nil)
		_ = os.Remove(held.Name())
		_ = held.Close()
	}
}

// recordWriter writes one process's records, one file a lock.
type recordWriter struct {
	mu   sync.Mutex
	base string
	// warn is where a record that could not be written is said.
	warn    io.Writer
	seq     int
	paths   map[string]string
	records map[string]*publishLockRecord
}

func (w *recordWriter) record(cookie, store string) error {
	if !ceph.IsPublishCookie(cookie) {
		return fmt.Errorf("%q is not a publish lock's cookie", cookie)
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	w.seq++
	path := w.base + "." + strconv.Itoa(w.seq) + publishLockRecordSuffix
	rec := &publishLockRecord{Cookie: cookie, Store: store}

	if err := writePublishLockRecord(path, rec); err != nil {
		// A RECORD IN PLACE THOUGH ITS WRITE FAILED (its directory's sync, after the rename) that
		// cannot be removed is kept as the lock's: a record of the cookie naming none of the heads
		// mapped under it would let a sweep remove the lock without unmapping them.
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			w.paths[cookie], w.records[cookie] = path, rec

			return nil
		}

		// THE LOCK IS TAKEN UNRECORDED, as every lock was before records: said, since one this
		// process leaves holds every publisher off for the stale bound.
		if w.warn != nil {
			fmt.Fprintf(w.warn, "warning: the publish lock this process takes is not recorded, so if it is "+
				"killed holding it every publisher waits %s: %v\n", ceph.StaleLockAfter, err)
		}

		return err
	}

	w.paths[cookie], w.records[cookie] = path, rec

	return nil
}

func (w *recordWriter) wrote(cookie, image string) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	rec, ok := w.records[cookie]
	if !ok {
		return errors.New("a head was written under a publish lock this process did not record")
	}

	rec.Wrote = append(rec.Wrote, image)

	return writePublishLockRecord(w.paths[cookie], rec)
}

func (w *recordWriter) forget(cookie string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if path, ok := w.paths[cookie]; ok {
		_ = os.Remove(path)
		delete(w.paths, cookie)
		delete(w.records, cookie)
	}
}

func writePublishLockRecord(path string, rec *publishLockRecord) error {
	body, err := json.Marshal(rec)
	if err != nil {
		return err
	}

	_, err = durablefile.Installer{}.Install(filepath.Dir(path), filepath.Base(path), 0o600, func(w io.Writer) error {
		_, err := w.Write(body)

		return err
	})

	return err
}

// readPublishLockRecord reads a record, following no link, refusing one whose cookie is not a
// publisher's or that names a head no import could map.
func readPublishLockRecord(path string) (publishLockRecord, error) {
	f, _, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		return publishLockRecord{}, err
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, maxPublishLockRecord+1))
	if err != nil {
		return publishLockRecord{}, err
	}

	var rec publishLockRecord
	if len(raw) > maxPublishLockRecord || json.Unmarshal(raw, &rec) != nil || !ceph.IsPublishCookie(rec.Cookie) {
		return publishLockRecord{}, errors.New("not a publish lock's record")
	}

	for _, image := range rec.Wrote {
		if image == "" || strings.ContainsAny(image, "/@ ") {
			return publishLockRecord{}, errors.New("a publish lock's record names no image a head could be")
		}
	}

	return rec, nil
}

// publishLockRemover removes a publish lock whose process is proved gone: the Ceph store.
type publishLockRemover interface {
	RemoveDeadPublishLock(ctx context.Context, cookie, store string, wrote []string) (bool, error)
}

// sweepDeadPublishLocks removes, through store, the publish lock each record in dir names whose
// process is proved gone, and the record once the cluster holds no lock under it. A record whose
// process may still run, or whose heads or lock could not be proved unmapped or removed, is kept,
// said, and asked again by the next process.
func sweepDeadPublishLocks(ctx context.Context, env cli.Env, dir string, store publishLockRemover) {
	sweep, err := os.OpenFile(filepath.Join(dir, publishLockSweepLock), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(env.Stdout, "warning: no publish lock a killed process left is removed by this pull, "+
				"whose sweep could not be held: %v\n", err)
		}

		return
	}
	defer func() { _ = sweep.Close() }()

	if err := flockWithin(ctx, sweep); err != nil {
		fmt.Fprintf(env.Stdout, "warning: no publish lock a killed process left is removed by this pull, "+
			"whose sweep could not be held: %v\n", err)

		return
	}

	var records []string

	for _, suffix := range []string{publishLockRecordSuffix, legacyRecordSuffix} {
		found, err := filepath.Glob(filepath.Join(dir, pullDirPattern+suffix))
		if err != nil {
			return
		}

		records = append(records, found...)
	}

	for _, record := range records {
		base, _, _ := strings.Cut(filepath.Base(record), ".")
		if !pullGone(filepath.Join(dir, base+pullHeldSuffix)) {
			continue
		}

		rec, err := readPublishLockRecord(record)
		if err != nil {
			fmt.Fprintf(env.Stdout, "warning: leaving %s, which could not be read as a publish lock's "+
				"record: %v\n", record, err)

			continue
		}

		removed, err := store.RemoveDeadPublishLock(ctx, rec.Cookie, rec.Store, rec.Wrote)
		if err != nil {
			fmt.Fprintf(env.Stdout, "warning: the publish lock a process that ended without releasing it took "+
				"is kept for now, and asked again by the next pull: %v\n", err)

			continue
		}

		if removed {
			fmt.Fprintf(env.Stdout, "removed the publish lock %s, which a process that ended without "+
				"releasing it held\n", rec.Cookie)
		}

		// A RECORD NAMING NO HEAD IS KEPT A WHILE, though no lock is held under it: its add may
		// yet land.
		if !removed && len(rec.Wrote) == 0 && recordYoung(record) {
			continue
		}

		_ = os.Remove(record)
	}

	// A PROCESS'S LOCK, ONCE IT HAS ENDED, goes too: one held is left, and its records with it.
	helds, err := filepath.Glob(filepath.Join(dir, pullDirPattern+pullHeldSuffix))
	if err != nil {
		return
	}

	for _, held := range helds {
		removeOrphanLock(held)
	}
}

// recordYoung says the record was written within youngRecordGrace, or that its age could not be
// told.
func recordYoung(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return true
	}

	return time.Since(info.ModTime()) < youngRecordGrace
}

// flockWithin takes f's lock exclusively, waiting no longer than ctx.
func flockWithin(ctx context.Context, f *os.File) error {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return nil
		}

		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}

		pause := time.NewTimer(250 * time.Millisecond)

		select {
		case <-ctx.Done():
			pause.Stop()

			return ctx.Err()
		case <-pause.C:
		}
	}
}

// pullGone reports whether the process whose lock is held is proved gone: its lock removed, or
// free to take. A lock that cannot be opened for another reason may still be held.
func pullGone(held string) bool {
	f, err := os.OpenFile(held, os.O_RDWR|unix.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}

	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()

	// TAKEN, AND GIVEN BACK BY THE CLOSE: a free lock is a process that ended, since a running
	// one holds its lock for as long as it runs.
	return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil
}
