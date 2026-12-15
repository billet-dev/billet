package firecracker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// listedWithin is List's answer, asked within a failure guard so a List held behind the lock
// fails the test rather than hanging it.
func listedWithin(h *harness) ([]*Instance, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	return h.p.List(ctx)
}

// A LIST IS NOT HELD BEHIND A FORK PROVING ITSELF (#1051): the restore gives the host-wide share
// up while it waits on its guest, so a List answers meanwhile, and reports the fork as its VMM
// runs, while the lease's own lock stays held, so no teardown of it runs until the proof ends.
func TestAListIsNotHeldBehindAForkProvingItself(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	var (
		listed    []*Instance
		listErr   error
		leaseHeld bool
	)

	h.hold.mu.Lock()
	h.hold.whileProving = func(string) {
		listed, listErr = listedWithin(h)

		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()

		if unlock, err := h.p.lockLease(ctx, theInstance); err == nil {
			unlock()
		} else {
			leaseHeld = errors.Is(err, context.DeadlineExceeded)
		}
	}
	h.hold.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) { h.serveVMM(t, id) }
	h.mu.Unlock()

	if _, err := h.p.Restore(t.Context(), aRestoreSpec(), "gold-1", h.theEvidence(t)); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if listErr != nil {
		t.Fatalf("a List while a fork proved itself: %v", listErr)
	}

	if len(listed) != 1 || listed[0].Name != theInstance || !listed[0].Running {
		t.Errorf("a List while a fork proved itself = %+v, want %s, running", listed, theInstance)
	}

	if !leaseHeld {
		t.Error("the lease's own lock was free while its fork proved itself, so a teardown could have run")
	}
}

// A LIST QUEUED BESIDE A LEASE WAITING ON THE RESTORE'S STRIPE ANSWERS, AND THE RESTORE ENDS (#1051).
// With the host share taken before the stripe, the waiter held a unit of the gate the List waited
// for, and the restore, taking its share back, waited behind the List: none moved. The stripe is
// taken first, so the waiter holds none of the gate.
func TestAListBesideALeaseWaitingOnAProvingForkAnswers(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	stripe := stripePath(filepath.Join(h.p.cfg.ChrootBase, ".billet-lifecycle-leases"), theInstance)
	waiting := make(chan struct{})

	var once sync.Once

	h.p.lifecycleWaits = func(path string, how int) {
		if path == stripe && how == unix.LOCK_EX {
			once.Do(func() { close(waiting) })
		}
	}

	var (
		proofEnded   atomic.Bool
		listErr      error
		takenAfter   = make(chan bool, 1)
		waiterFailed = make(chan error, 1)
	)

	h.hold.mu.Lock()
	// THE PROOF OVER BY THE TIME THE FORK IS RELEASED, while the restore still holds the stripe.
	h.hold.whileReleasing = func(string) { proofEnded.Store(true) }
	h.hold.whileProving = func(string) {
		// THE SAME LEASE'S NEXT LOCK, QUEUED on the stripe the restore holds.
		go func() {
			unlock, err := h.p.lockLease(t.Context(), theInstance)
			if err != nil {
				waiterFailed <- err

				return
			}

			takenAfter <- proofEnded.Load()

			unlock()
		}()

		select {
		case <-waiting:
		case <-time.After(10 * time.Second):
			listErr = errors.New("the second lock never waited on the lease's stripe")

			return
		}

		_, listErr = listedWithin(h)
	}
	h.hold.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) {
		h.serveVMM(t, id)
	}
	h.mu.Unlock()

	_, err := h.p.Restore(t.Context(), aRestoreSpec(), "gold-1", h.theEvidence(t))
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if listErr != nil {
		t.Errorf("a List beside a lease waiting on a proving fork: %v", listErr)
	}

	select {
	case after := <-takenAfter:
		if !after {
			t.Error("the lease's next lock was taken while its restore still held it")
		}
	case err := <-waiterFailed:
		t.Errorf("the lease's next lock: %v", err)
	case <-time.After(10 * time.Second):
		t.Error("the lease's next lock was never taken once its restore ended")
	}
}

// A SHARE THAT CANNOT BE TAKEN BACK UNWINDS NOTHING (#1051): the unwind removes the jail before its
// record, and a List between the two would clean the record up beside it, so a restore that lost the
// host-wide share leaves its fork, never released, for a later Destroy.
func TestARestoreThatCannotTakeItsShareBackUnwindsNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	hostLock := filepath.Join(h.p.cfg.ChrootBase, ".billet-lifecycle.lock")

	h.hold.mu.Lock()
	h.hold.whileProving = func(string) {
		// THE HOST'S LOCK MADE SOMETHING NO FLOCK OPENS, while the share is given up.
		if err := os.Remove(hostLock); err != nil {
			t.Errorf("remove the host's lock: %v", err)
		}

		if err := os.Mkdir(hostLock, 0o700); err != nil {
			t.Errorf("put a directory where the host's lock was: %v", err)
		}
	}
	h.hold.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) { h.serveVMM(t, id) }
	h.mu.Unlock()

	_, err := h.p.Restore(t.Context(), aRestoreSpec(), "gold-1", h.theEvidence(t))
	if !errors.Is(err, errHostShareLost) {
		t.Fatalf("Restore whose share could not be taken back = %v, want errHostShareLost", err)
	}

	if _, statErr := os.Stat(h.p.jailFor(theInstance).dir()); statErr != nil {
		t.Errorf("a restore that lost the host-wide share unwound its jail: %v", statErr)
	}

	for _, event := range h.hold.events() {
		if strings.HasPrefix(event, "release") {
			t.Errorf("a fork whose restore lost the host-wide share was asked to release: %v", h.hold.events())
		}
	}

	// THE LOCK PUT BACK, a Destroy finishes what the restore left.
	if err := os.Remove(hostLock); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("the Destroy after: %v", err)
	}

	if _, statErr := os.Stat(h.p.jailFor(theInstance).dir()); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("the Destroy after left the jail: %v", statErr)
	}
}

// A LIST DOES NOT HOLD THE WHOLE GATE WHILE ANOTHER PROCESS HOLDS THE HOST'S FLOCK (#1051). Another
// process whose lease lock takes the host share before its stripe holds that share while it waits on a
// proving restore's stripe here; a List holding the whole gate across its wait for the flock kept the
// restore from taking its own share back, and nothing moved. Played here by a descriptor of the test's
// own, which flock tells apart from the provider's as it does another process's.
func TestARestoreTakesItsShareBackWhileAListWaitsOnAnotherProcess(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	hostLock := filepath.Join(h.p.cfg.ChrootBase, ".billet-lifecycle.lock")
	listWaits := make(chan struct{})

	var once sync.Once

	h.p.lifecycleWaits = func(path string, how int) {
		if path == hostLock && how == unix.LOCK_EX {
			once.Do(func() { close(listWaits) })
		}
	}

	// THE OTHER PROCESS'S SHARE, held until the restore has ended.
	other, err := os.OpenFile(hostLock, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	defer other.Close()

	listed := make(chan error, 1)

	h.hold.mu.Lock()
	h.hold.whileProving = func(string) {
		if err := unix.Flock(int(other.Fd()), unix.LOCK_SH); err != nil {
			t.Errorf("take the other process's share: %v", err)

			return
		}

		go func() {
			_, err := h.p.List(t.Context())
			listed <- err
		}()

		select {
		case <-listWaits:
		case <-time.After(10 * time.Second):
			t.Error("the List never waited on the other process's share")
		}
	}
	h.hold.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) { h.serveVMM(t, id) }
	h.mu.Unlock()

	restored := make(chan error, 1)

	go func() {
		_, err := h.p.Restore(t.Context(), aRestoreSpec(), "gold-1", h.theEvidence(t))
		restored <- err
	}()

	// A FAILURE GUARD, not the condition: the retake's own bound is minutes.
	var restoreDone bool

	select {
	case err := <-restored:
		restoreDone = true

		if err != nil {
			t.Errorf("Restore beside a List waiting on another process: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Error("the restore could not take its share back while a List waited on another process")
	}

	if err := unix.Flock(int(other.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-listed:
		if err != nil {
			t.Errorf("the List once the other process let go: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Error("the List never answered once the other process let go")
	}

	// THE RESTORE JOINED on every way out, once the other process let go.
	if !restoreDone {
		<-restored
	}
}

// A LIST WAITING ON ANOTHER PROCESS STILL KEEPS THIS PROCESS'S NEW LEASES OUT, a burst at a time (#1051):
// one that gave the gate back after each try let every launch here slip in, and needed both processes
// idle at once to list at all.
func TestAListWaitingOnAnotherProcessKeepsNewLeasesOut(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	// A BURST LONGER THAN ANY STALL OF THIS TEST'S, so the lease below is asked inside it: the List
	// still tries every poll within it, and lists as soon as the other process lets go.
	h.p.gateBurst = time.Minute

	hostLock := filepath.Join(h.p.cfg.ChrootBase, ".billet-lifecycle.lock")
	listWaits := make(chan struct{})

	var once sync.Once

	h.p.lifecycleWaits = func(path string, how int) {
		if path == hostLock && how == unix.LOCK_EX {
			once.Do(func() { close(listWaits) })
		}
	}

	if err := os.MkdirAll(h.p.cfg.ChrootBase, 0o700); err != nil {
		t.Fatal(err)
	}

	other, err := os.OpenFile(hostLock, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	defer other.Close()

	if err := unix.Flock(int(other.Fd()), unix.LOCK_SH); err != nil {
		t.Fatal(err)
	}

	listed := make(chan error, 1)

	go func() {
		_, err := h.p.List(t.Context())
		listed <- err
	}()

	// THE LIST JOINED on every way out, once the other process let go.
	defer func() {
		if err := unix.Flock(int(other.Fd()), unix.LOCK_UN); err != nil {
			t.Error(err)
		}

		select {
		case err := <-listed:
			if err != nil {
				t.Errorf("the List once the other process let go: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Error("the List never answered once the other process let go")
		}
	}()

	select {
	case <-listWaits:
	case <-time.After(10 * time.Second):
		t.Fatal("the List never waited on the other process's share")
	}

	// WITHIN THE BURST the List holds the whole gate, so a new lease here waits until its deadline.
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	unlock, err := h.p.lockLease(ctx, "billet-0123456789abcdef0123456789abcdee")

	cancel()

	if err == nil {
		unlock()
		t.Error("a new lease was taken while a List waited on another process")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a new lease while a List waited on another process failed as %v, want it to wait out its deadline", err)
	}
}
