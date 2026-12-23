package ceph

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// recorded is a PublishLockRecorder that keeps what it was told, in order.
type recorded struct {
	events []string
	failOn bool
	// failWrote fails every Wrote.
	failWrote bool
	// before, when set, runs at each Record before it is kept.
	before func()
}

func (r *recorded) recorder() PublishLockRecorder {
	return PublishLockRecorder{
		Record: func(cookie, _ string) error {
			if r.before != nil {
				r.before()
			}

			r.events = append(r.events, "record "+cookie)
			if r.failOn {
				return errors.New("the record could not be written")
			}

			return nil
		},
		Wrote: func(cookie, image string) error {
			r.events = append(r.events, "wrote "+cookie+" "+image)
			if r.failWrote {
				return errors.New("the record could not be written")
			}

			return nil
		},
		Forget: func(cookie string) { r.events = append(r.events, "forget "+cookie) },
	}
}

// A PUBLISH LOCK IS RECORDED BEFORE IT IS ASKED FOR AND FORGOTTEN ONCE RELEASED (#1536), so a
// kill between the two leaves a record of a lock that may have landed; one refused is forgotten,
// one whose add's fate is unknown is kept, and a record that cannot be written takes the lock
// unrecorded, as every lock was taken before records.
func TestAPublishLockIsRecordedBeforeItIsAskedForAndForgottenOnceReleased(t *testing.T) {
	t.Parallel()

	f := &importFake{}
	c := importClient(t, f)

	addedBeforeRecord := false

	r := recorded{}
	r.before = func() { addedBeforeRecord = f.ranWith("lock", "add") }
	c.RecordPublishLocks(r.recorder())

	lock, err := c.TakePublishLock(t.Context(), importAt)
	if err != nil {
		t.Fatalf("TakePublishLock: %v", err)
	}

	cookie := lock.cookie

	if len(r.events) != 1 || r.events[0] != "record "+cookie {
		t.Fatalf("taking the lock was recorded as %q, want its cookie recorded alone", r.events)
	}

	// THE RECORD FIRST: the cluster saw the add only after it.
	if addedBeforeRecord || !f.ranWith("lock", "add") {
		t.Fatalf("the lock was asked for before it was recorded, or never; billet ran %v", f.calls)
	}

	if err := lock.Release(t.Context()); err != nil {
		t.Fatalf("Release: %v", err)
	}

	if want := []string{"record " + cookie, "forget " + cookie}; !slices.Equal(r.events, want) {
		t.Fatalf("taking and releasing the lock was recorded as %q, want %q", r.events, want)
	}

	// REFUSED, PROVED NEVER TAKEN: forgotten.
	held := &importFake{lockHeld: "billet-import-otherhost-7-0123456789abcdef-1796000000"}
	c = importClient(t, held)

	var refused recorded
	c.RecordPublishLocks(refused.recorder())

	if _, err := c.TakePublishLock(t.Context(), importAt); err == nil {
		t.Fatal("a lock another holds was taken")
	}

	if len(refused.events) != 2 || refused.events[1] != "forget "+refused.events[0][len("record "):] {
		t.Errorf("a refused lock was recorded as %q, want recorded and then forgotten", refused.events)
	}

	// AN ADD WHOSE FATE IS UNKNOWN IS KEPT, since the lock may have landed.
	ambiguous := &importFake{lockAddErr: errors.New("the answer was lost")}
	c = importClient(t, ambiguous)

	var unknown recorded
	c.RecordPublishLocks(unknown.recorder())

	// THE ABANDONED MAP FULL, so only the add's own answer can keep the record.
	for i := range abandonedLimit {
		c.abandon("billet-images/"+LockImageName, fmt.Sprintf("billet-import-filler-%d-0123456789abcdef-1", i))
	}

	if lock, err := c.TakePublishLock(t.Context(), importAt); err == nil || lock != nil {
		t.Fatalf("an add whose answer was lost took the lock: %v", err)
	}

	if len(unknown.events) != 1 {
		t.Errorf("a lock whose add's fate is unknown was recorded as %q, want recorded and kept", unknown.events)
	}

	// A RECORD THAT CANNOT BE WRITTEN TAKES THE LOCK UNRECORDED, and nothing written under it is
	// asked of a recorder that holds no record of it.
	unwritten := &importFake{}
	c = importClient(t, unwritten)

	failing := &recorded{failOn: true}
	c.RecordPublishLocks(failing.recorder())

	taken, err := c.TakePublishLock(t.Context(), importAt)
	if err != nil {
		t.Fatalf("a lock whose record could not be written was refused: %v", err)
	}

	if err := taken.recordWrite("ubuntu-2404-x64"); err != nil {
		t.Fatalf("a write under an unrecorded lock was refused: %v", err)
	}

	if err := taken.Release(t.Context()); err != nil {
		t.Fatalf("Release: %v", err)
	}

	if len(failing.events) != 1 {
		t.Errorf("an unrecorded lock was told to its recorder as %q, want its failed record alone", failing.events)
	}
}

// A HEAD WHOSE WRITE CANNOT BE RECORDED IS NEVER MAPPED (#1536): a record naming no head would let a
// later process remove the lock without unmapping it.
func TestAHeadWhoseWriteCannotBeRecordedIsNeverMapped(t *testing.T) {
	t.Parallel()

	raw, device := stageRaw(t, "a filesystem, in spirit")
	f := &importFake{device: device}
	c := importClient(t, f)

	c.RecordPublishLocks((&recorded{failWrote: true}).recorder())

	if _, err := c.ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt); err == nil {
		t.Fatal("an import whose head's write could not be recorded went on")
	}

	if f.ranWith("device", "map") {
		t.Errorf("the head was mapped though its write could not be recorded; billet ran %v", f.calls)
	}
}

// A COOKIE'S HOSTNAME IS IN THE SHAPE ITS RECORD IS READ IN (#1536), whatever the host says.
func TestACookiesHostnameIsInTheShapeItsRecordIsReadIn(t *testing.T) {
	t.Parallel()

	for _, host := range []string{"node-1.example", "a host:with odd/bytes", "", "ü"} {
		cookie := "billet-import-" + cookieHost(host) + "-41-0123456789abcdef-1796000000"
		if !IsPublishCookie(cookie) {
			t.Errorf("a host named %q makes the cookie %q, which no record of it reads", host, cookie)
		}
	}
}

// A DEAD PUBLISHER'S LOCK IS REMOVED BY ITS COOKIE ALONE (#1536): the one the cluster holds under
// it, with its locker; never a lock held under any other cookie, and never by a cookie that is
// not a publisher's.
func TestADeadPublishersLockIsRemovedByItsCookieAlone(t *testing.T) {
	t.Parallel()

	const dead = "billet-import-deadhost-41-0123456789abcdef-1796000000"

	f := &importFake{lockHeld: dead}
	c := importClient(t, f)

	removed, err := c.RemoveDeadPublishLock(t.Context(), dead, "", nil)
	if err != nil || !removed {
		t.Fatalf("RemoveDeadPublishLock = %v, %v; want the dead publisher's lock removed", removed, err)
	}

	if !f.ranWith("lock", "rm", "billet-images/"+LockImageName, dead, "client.4242") {
		t.Errorf("the lock was not removed by its cookie and locker; billet ran %v", f.calls)
	}

	if f.lockHeld != "" {
		t.Errorf("the lock is still held as %q", f.lockHeld)
	}

	// ANOTHER COOKIE'S LOCK IS NEVER TOUCHED, nor the head its holder maps, though the dead one
	// recorded writing it.
	live := &importFake{
		lockHeld:   "billet-import-livehost-42-fedcba9876543210-1796000001",
		deviceList: `[{"id":"3","pool":"billet-images","name":"ubuntu-2404-x64","snap":"-","device":"/dev/rbd3"}]`,
	}
	c = importClient(t, live)

	if removed, err := c.RemoveDeadPublishLock(t.Context(), dead, "", []string{"ubuntu-2404-x64"}); err != nil || removed {
		t.Errorf("RemoveDeadPublishLock of a lock held under another cookie = %v, %v; want nothing removed",
			removed, err)
	}

	if live.ranWith("lock", "rm") || live.ranWith("device", "unmap") {
		t.Errorf("a lock held under another cookie, or its holder's head, was touched; billet ran %v", live.calls)
	}

	// NOT A PUBLISHER'S COOKIE: refused before the cluster is asked.
	script := &importFake{lockHeld: "billet-build-deadhost-9"}
	c = importClient(t, script)

	if _, err := c.RemoveDeadPublishLock(t.Context(), "billet-build-deadhost-9", "", nil); err == nil {
		t.Error("a cookie that is no publisher's was taken for one")
	}

	if script.ranWith("lock") {
		t.Errorf("the cluster was asked for a cookie that is no publisher's; billet ran %v", script.calls)
	}
}

// A DEAD PUBLISHER'S HEAD IS UNMAPPED BEFORE ITS LOCK IS REMOVED (#1536): what a killed import
// queued in the kernel lands whenever the cluster answers, so the head it recorded writing that
// this host still maps is unmapped first, and an unmap that does not succeed keeps the lock; a
// mapping the record does not name, a snapshot's or another pool's, is never touched.
func TestADeadPublishersHeadIsUnmappedBeforeItsLockIsRemoved(t *testing.T) {
	t.Parallel()

	const dead = "billet-import-deadhost-41-0123456789abcdef-1796000000"

	mapped := `[{"id":"3","pool":"billet-images","name":"ubuntu-2404-x64","snap":"-","device":"/dev/rbd3"},` +
		`{"id":"4","pool":"billet-images","name":"origin-ubuntu-2404-x64","snap":"-","device":"/dev/rbd4"},` +
		`{"id":"5","pool":"billet-images","name":"ubuntu-2404-x64","snap":"g20261201000000","device":"/dev/rbd5"},` +
		`{"id":"6","pool":"billet-cache","name":"ubuntu-2404-x64","snap":"-","device":"/dev/rbd6"}]`

	f := &importFake{lockHeld: dead, deviceList: mapped}
	c := importClient(t, f)

	if removed, err := c.RemoveDeadPublishLock(t.Context(), dead, "", []string{"ubuntu-2404-x64"}); err != nil || !removed {
		t.Fatalf("RemoveDeadPublishLock = %v, %v; want its head unmapped and its lock removed", removed, err)
	}

	unmapAt, rmAt := -1, -1
	for i, call := range f.calls {
		joined := strings.Join(call, " ")

		switch {
		case strings.Contains(joined, "device unmap /dev/rbd3"):
			unmapAt = i
		case strings.Contains(joined, " lock rm "):
			rmAt = i
		case strings.Contains(joined, "device unmap"):
			t.Errorf("unmapped a mapping the record does not name: %v", call)
		}
	}

	if unmapAt < 0 || rmAt < 0 || unmapAt > rmAt {
		t.Errorf("unmapped at %d and removed the lock at %d; want the head unmapped first. billet ran %v",
			unmapAt, rmAt, f.calls)
	}

	// AN UNMAP THAT FAILS KEEPS THE LOCK.
	stuck := &importFake{lockHeld: dead, deviceList: mapped, unmapErr: errors.New("rbd: unmap failed: (5) Input/output error")}
	c = importClient(t, stuck)

	if removed, err := c.RemoveDeadPublishLock(t.Context(), dead, "", []string{"ubuntu-2404-x64"}); err == nil || removed {
		t.Fatalf("RemoveDeadPublishLock over a head that would not unmap = %v, %v; want the lock kept", removed, err)
	}

	if stuck.ranWith("lock", "rm") || stuck.lockHeld != dead {
		t.Errorf("a lock whose holder's head would not unmap was removed; billet ran %v", stuck.calls)
	}
}

// AN IMPORT SAYS WHICH HEAD IT WRITES BEFORE IT MAPS IT (#1536), under the cookie it holds.
func TestAnImportRecordsTheHeadItWritesBeforeItMapsIt(t *testing.T) {
	t.Parallel()

	raw, device := stageRaw(t, "a filesystem, in spirit")
	f := &importFake{device: device}
	c := importClient(t, f)

	mappedAtWrote := true

	var r recorded

	rec := r.recorder()
	inner := rec.Wrote
	rec.Wrote = func(cookie, image string) error {
		mappedAtWrote = f.ranWith("device", "map")

		return inner(cookie, image)
	}
	c.RecordPublishLocks(rec)

	if _, err := c.ImportGeneration(t.Context(), "ubuntu-2404-x64", raw, "x86_64", "2.336.0", "", "7", importAt); err != nil {
		t.Fatalf("import: %v", err)
	}

	if len(r.events) != 3 || !strings.HasPrefix(r.events[0], "record ") ||
		r.events[1] != "wrote "+strings.TrimPrefix(r.events[0], "record ")+" ubuntu-2404-x64" ||
		r.events[2] != "forget "+strings.TrimPrefix(r.events[0], "record ") {
		t.Fatalf("the import recorded %q, want its lock, its head and then its release", r.events)
	}

	if mappedAtWrote {
		t.Error("the head was mapped before the import recorded writing it")
	}
}

// A PUBLISH LOCK IS RELEASED IN THE STORE IT WAS TAKEN IN, OR NOT AT ALL (#2397): its release is bound to that
// store whatever context it is handed, its every command sent that cluster's monitors, and a release that cannot
// be bound there removes nothing, its cookie abandoned for this process's next attempt.
func TestAPublishLockIsReleasedInTheStoreItWasTakenIn(t *testing.T) {
	t.Parallel()

	f := &importFake{}
	c := importClient(t, f)

	lock, err := c.TakePublishLock(t.Context(), importAt)
	if err != nil {
		t.Fatalf("TakePublishLock: %v", err)
	}

	if lock.store == "" {
		t.Fatal("the lock recorded no store it was taken in")
	}

	// HANDED A CONTEXT BOUND TO NOTHING: bound again, to the lock's store, its every command sent that store's
	// monitors, and the lock removed.
	before := len(f.calls)

	if err := lock.Release(t.Context()); err != nil {
		t.Fatalf("Release: %v", err)
	}

	removed := false

	for _, call := range f.calls[before:] {
		if !slices.Contains(call, "-m") {
			t.Errorf("the release ran %v unbound", call)
		}

		if slices.Contains(call, "lock") && slices.Contains(call, "rm") {
			removed = true
		}
	}

	if !removed {
		t.Errorf("the release removed no lock; it ran %v", f.calls[before:])
	}

	// ITS STORE NOT THIS CLIENT'S NOW: nothing removed.
	moved := &importFake{}
	c = importClient(t, moved)

	lock, err = c.TakePublishLock(t.Context(), importAt)
	if err != nil {
		t.Fatalf("TakePublishLock: %v", err)
	}

	// TAKEN IN ANOTHER STORE THAN THIS CLIENT'S, as a handle carried from before a move would be.
	lock.store = "ceph:bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb/billet-cache"
	before = len(moved.calls)

	if err := lock.Release(t.Context()); !errors.Is(err, ErrStoreElsewhere) {
		t.Fatalf("a lock released in a store it was not taken in answered %v, want it refused as elsewhere", err)
	}

	for _, call := range moved.calls[before:] {
		if slices.Contains(call, "lock") || slices.Contains(call, "image-meta") {
			t.Errorf("a release that could not be bound ran %v", call)
		}
	}

	if !c.wasAbandoned(lock.image, lock.cookie) {
		t.Error("a release that could not be bound left its cookie unabandoned, for this process's next attempt")
	}
}
