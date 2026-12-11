package ceph

import (
	"errors"
	"slices"
	"testing"
)

// recorded is a PublishLockRecorder that keeps what it was told, in order.
type recorded struct {
	events []string
	failOn bool
}

func (r *recorded) recorder() PublishLockRecorder {
	return PublishLockRecorder{
		Record: func(cookie string) error {
			r.events = append(r.events, "record "+cookie)
			if r.failOn {
				return errors.New("the record could not be written")
			}

			return nil
		},
		Forget: func(cookie string) { r.events = append(r.events, "forget "+cookie) },
	}
}

// A PUBLISH LOCK IS RECORDED BEFORE IT IS ASKED FOR AND FORGOTTEN ONCE RELEASED (#1536), so a
// kill between the two leaves a record of a lock that may have landed; one refused is forgotten,
// one whose add's fate is unknown is kept, and a record that cannot be written takes no lock.
func TestAPublishLockIsRecordedBeforeItIsAskedForAndForgottenOnceReleased(t *testing.T) {
	t.Parallel()

	f := &importFake{}
	c := importClient(t, f)

	var r recorded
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
	if !f.ranWith("lock", "add") {
		t.Fatalf("the lock was never asked for; billet ran %v", f.calls)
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

	if lock, err := c.TakePublishLock(t.Context(), importAt); err == nil || lock != nil {
		t.Fatalf("an add whose answer was lost took the lock: %v", err)
	}

	if len(unknown.events) != 1 || !c.wasAbandoned("billet-images/"+LockImageName, unknown.events[0][len("record "):]) {
		t.Errorf("a lock whose add's fate is unknown was recorded as %q, want recorded, kept and abandoned",
			unknown.events)
	}

	// A RECORD THAT CANNOT BE WRITTEN TAKES NO LOCK.
	unwritten := &importFake{}
	c = importClient(t, unwritten)

	c.RecordPublishLocks((&recorded{failOn: true}).recorder())

	if _, err := c.TakePublishLock(t.Context(), importAt); err == nil {
		t.Fatal("a lock was taken whose record could not be written")
	}

	if unwritten.ranWith("lock", "add") {
		t.Errorf("the lock was asked for though its record could not be written; billet ran %v", unwritten.calls)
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

	removed, err := c.RemoveDeadPublishLock(t.Context(), dead)
	if err != nil || !removed {
		t.Fatalf("RemoveDeadPublishLock = %v, %v; want the dead publisher's lock removed", removed, err)
	}

	if !f.ranWith("lock", "rm", "billet-images/"+LockImageName, dead, "client.4242") {
		t.Errorf("the lock was not removed by its cookie and locker; billet ran %v", f.calls)
	}

	if f.lockHeld != "" {
		t.Errorf("the lock is still held as %q", f.lockHeld)
	}

	// ANOTHER COOKIE'S LOCK IS NEVER TOUCHED.
	live := &importFake{lockHeld: "billet-import-livehost-42-fedcba9876543210-1796000001"}
	c = importClient(t, live)

	if removed, err := c.RemoveDeadPublishLock(t.Context(), dead); err != nil || removed {
		t.Errorf("RemoveDeadPublishLock of a lock held under another cookie = %v, %v; want nothing removed",
			removed, err)
	}

	if live.ranWith("lock", "rm") {
		t.Errorf("a lock held under another cookie was removed; billet ran %v", live.calls)
	}

	// NOT A PUBLISHER'S COOKIE: refused before the cluster is asked.
	script := &importFake{lockHeld: "billet-build-deadhost-9"}
	c = importClient(t, script)

	if _, err := c.RemoveDeadPublishLock(t.Context(), "billet-build-deadhost-9"); err == nil {
		t.Error("a cookie that is no publisher's was taken for one")
	}

	if script.ranWith("lock") {
		t.Errorf("the cluster was asked for a cookie that is no publisher's; billet ran %v", script.calls)
	}
}
