package firecracker

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/provider"
)

// A SUSPENSION WHOSE GUEST'S SERVICE WAS NEVER REACHED IS UNDONE IN ONE ASK (#1687): its barrier was
// never asked, so no guest is asked to let go of it, and a service not yet listening keeps nothing
// could-not-tell.
func TestASuspensionWhoseGuestWasNeverReachedIsUndoneAtOnce(t *testing.T) {
	t.Parallel()

	h, guest, _, _, _ := suspendTestHarness(t)

	guest.mu.Lock()
	guest.paused = func() bool { return true }
	guest.mu.Unlock()

	_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("a suspension whose guest was never reached = %v, want aborted at once", err)
	}

	guest.mu.Lock()
	dials := guest.dials
	guest.mu.Unlock()

	if dials != 1 {
		t.Errorf("the guest was dialled %d times, want its suspend's alone", dials)
	}

	assertUndone(t, h)
}

// A BARRIER IS RECORDED ASKED BEFORE ITS REQUEST REACHES THE GUEST (#1687), so an undo of one it may
// hold asks it to let go of it.
func TestABarrierIsRecordedAskedBeforeItsGuestHearsIt(t *testing.T) {
	t.Parallel()

	h, guest, _, _, _ := suspendTestHarness(t)

	var unasked, recorded bool

	guest.mu.Lock()
	guest.onSuspend = func() {
		if res, err := resourcesOf(h.p.jailFor(theInstance)); err == nil && res.Suspend != nil {
			recorded, unasked = true, res.Suspend.Unasked
		}
	}
	guest.suspendAnswer = guestcheckout.Report{State: guestcheckout.Unsettled, Why: guestcheckout.WhyHolders}
	guest.mu.Unlock()

	if _, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	}); !errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("a suspension its guest refused = %v, want aborted", err)
	}

	if !recorded || unasked {
		t.Errorf("when its guest heard its barrier the jail recorded a suspension %t, unasked %t; want asked",
			recorded, unasked)
	}

	if asked := guest.asked(); len(asked) != 2 || !strings.HasPrefix(asked[1], guestcheckout.RequestUnsuspend+" ") {
		t.Errorf("the guest was asked %q, want its suspend and then its release", asked)
	}
}

// TWO SUSPENSIONS AT ONCE ARE ADMITTED AGAINST THE ROOM BOTH NEED (#1687): one is held while the
// other runs, and the room is given back once it returns.
func TestTwoSuspensionsAreAdmittedAgainstTheRoomBothNeed(t *testing.T) {
	t.Parallel()

	const memory = 1 << 30

	scratch, sealed := uint64(scratchSize(memory)), uint64(memory+maxCapturedState+scratchSlack)
	need := scratch + sealed

	// ROOM FOR ONE AND A HALF, wherever each part lands.
	for name, tc := range map[string]room{
		"one filesystem":  {"scratch": {need + need/2, 1}, "generations": {need + need/2, 1}},
		"two filesystems": {"scratch": {scratch + scratch/2, 1}, "generations": {sealed + sealed/2, 2}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.p.scratchDir, h.p.generationsDir = t.TempDir(), t.TempDir()
			h.p.freeBytes = room{h.p.scratchDir: tc["scratch"], h.p.generationsDir: tc["generations"]}.free

			first, err := h.p.reserveRoom(memory)
			if err != nil {
				t.Fatalf("the first suspension's room: %v", err)
			}

			if _, err := h.p.reserveRoom(memory); err == nil || !strings.Contains(err.Error(), "in flight") {
				t.Fatalf("a second suspension beside the first = %v, want refused for what the first holds", err)
			}

			first()
			first()

			second, err := h.p.reserveRoom(memory)
			if err != nil {
				t.Fatalf("the second suspension once the first gave its room back: %v", err)
			}

			second()

			if h.p.suspendRoom.scratch != 0 || h.p.suspendRoom.sealed != 0 {
				t.Errorf("the room held after every release is %d and %d", h.p.suspendRoom.scratch,
					h.p.suspendRoom.sealed)
			}
		})
	}
}

// A SUSPENSION HOLDS ITS ROOM FOR AS LONG AS IT RUNS (#1687), and gives it back when it returns.
func TestASuspensionHoldsItsRoomWhileItRuns(t *testing.T) {
	t.Parallel()

	h, guest, _, _, _ := suspendTestHarness(t)

	var during int64

	guest.mu.Lock()
	guest.onSuspend = func() {
		h.p.suspendRoom.mu.Lock()
		during = h.p.suspendRoom.scratch
		h.p.suspendRoom.mu.Unlock()
	}
	guest.mu.Unlock()

	if _, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	}); err != nil {
		t.Fatalf("SuspendWorkspace: %v", err)
	}

	if during <= 0 {
		t.Errorf("the suspension held %d bytes of scratch while it ran, want its own", during)
	}

	if h.p.suspendRoom.scratch != 0 || h.p.suspendRoom.sealed != 0 {
		t.Errorf("the suspension left %d and %d bytes held", h.p.suspendRoom.scratch, h.p.suspendRoom.sealed)
	}
}

// A RESUME RECORDS THE GENERATIONS DIRECTORY ITS SUSPENSION WAS READ FROM (#1687), and one read under
// another is never let go of here: its jail is kept, and nothing of it is asked of the store.
func TestAResumeReadUnderAnotherGenerationsDirectoryIsKept(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	var named string

	r.guest.mu.Lock()
	r.guest.onWake = func() {
		if res, err := resourcesOf(r.p.jailFor(theResumed)); err == nil && res.ResumedFrom != nil {
			named = res.ResumedFrom.Generations
		}
	}
	r.guest.mu.Unlock()

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err != nil {
		t.Fatalf("ResumeWorkspace: %v", err)
	}

	if named != r.p.generationsDir {
		t.Errorf("the resume recorded its generations under %q, want %q", named, r.p.generationsDir)
	}

	elsewhere := suspendedHarness(t, func(res *resources) {
		res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: theSuspension, Woken: true,
			Generations: "/var/lib/billet-elsewhere/generations"}
	})

	if _, err := elsewhere.p.Destroy(t.Context(), theInstance); err == nil ||
		!strings.Contains(err.Error(), "kept for a person") {
		t.Errorf("a resume read under another generations directory = %v, want its jail kept", err)
	}

	if _, err := os.Stat(elsewhere.p.jailFor(theInstance).dir()); err != nil {
		t.Errorf("its jail was removed: %v", err)
	}

	if calls := elsewhere.disk.calledSuspensions(); len(calls) != 0 {
		t.Errorf("the store was asked %q of a resume read elsewhere", calls)
	}

	if slices.Contains(elsewhere.disk.discards(), theInstance) {
		t.Error("its root was discarded")
	}

	// AN EARLIER BILLET'S RECORD, NAMING NONE, IS THIS NODE'S.
	earlier := suspendedHarness(t, func(res *resources) {
		res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: theSuspension, Woken: true}
	})

	if teardown, err := earlier.p.Destroy(t.Context(), theInstance); err != nil || teardown != provider.TeardownStopped {
		t.Errorf("an earlier billet's woken resume = %v, %v; want let go of", teardown, err)
	}
}
