package firecracker

import (
	"errors"
	"os"
	"path/filepath"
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

// A RESUME RECORDS THE GENERATIONS DIRECTORY ITS SUSPENSION WAS READ FROM (#1687), and the sealed files
// of one read under another are never looked for here: what this node's directory holds of that
// generation is not its, and its teardown goes on.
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

	for name, finish := range map[string]func(h *harness) error{
		"its teardown": func(h *harness) error {
			_, err := h.p.Destroy(t.Context(), theInstance)

			return err
		},
		"its resume's end": func(h *harness) error {
			j := h.p.jailFor(theInstance)

			res, err := resourcesOf(j)
			if err != nil {
				return err
			}

			return h.p.finishResumedLocked(t.Context(), j, &res, h.disk)
		},
	} {
		elsewhere := suspendedHarness(t, func(res *resources) {
			res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: theSuspension, Woken: true,
				Generations: "/var/lib/billet-elsewhere/generations"}
		})

		// FILES OF THE SAME NAMES HERE ARE NOT ITS.
		dir, err := elsewhere.p.prepareGenerationDir(theWorkspaceID, theSuspension)
		if err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(dir, generationStateFile), []byte("sealed"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := finish(elsewhere); err != nil {
			t.Errorf("%s of a resume read under another generations directory: %v", name, err)
		}

		if _, err := os.Stat(filepath.Join(dir, generationStateFile)); err != nil {
			t.Errorf("%s removed this node's files of the same generation: %v", name, err)
		}

		if calls := strings.Join(elsewhere.disk.calledSuspensions(), ","); !strings.Contains(calls, "unresume ") {
			t.Errorf("%s asked the store %q, want its snapshots let go of all the same", name, calls)
		}
	}

	// AN EARLIER BILLET'S RECORD, NAMING NONE, IS THIS NODE'S: its sealed files here are let go of.
	earlier := suspendedHarness(t, func(res *resources) {
		res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: theSuspension, Woken: true}
	})

	dir, err := earlier.p.prepareGenerationDir(theWorkspaceID, theSuspension)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, generationStateFile), []byte("sealed"), 0o600); err != nil {
		t.Fatal(err)
	}

	if teardown, err := earlier.p.Destroy(t.Context(), theInstance); err != nil || teardown != provider.TeardownStopped {
		t.Errorf("an earlier billet's woken resume = %v, %v; want let go of", teardown, err)
	}

	if _, err := os.Stat(filepath.Join(dir, generationStateFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an earlier billet's woken resume kept its sealed files here: %v", err)
	}
}

// A RESUME HOLDS ITS SCRATCH'S ROOM BESIDE EVERY SUSPENSION IN FLIGHT (#1687): one that would not fit
// beside them is refused before its generation is claimed, and asked again once they return.
func TestAResumeIsAdmittedAgainstTheRoomOthersHold(t *testing.T) {
	t.Parallel()

	r := newResumeHarness(t)

	need := uint64(scratchSize(int64(aResumeSpec(t).Memory)))
	r.p.freeBytes = room{r.p.scratchDir: {need + need/2, 1}, r.p.generationsDir: {need + need/2, 1}}.free

	// A SUSPENSION IN FLIGHT HOLDS HALF ITS ROOM AND MORE.
	held, err := r.p.reserve("a suspension", 0, int64(need/2)+1, 0)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); !errors.Is(err,
		provider.ErrWorkspaceNotReady) || !strings.Contains(err.Error(), "in flight") {
		t.Fatalf("a resume beside a suspension holding its room = %v, want not ready for it", err)
	}

	if _, claimed, err := r.p.readGenerationClaim(theWorkspaceID, theSuspension); claimed || err != nil {
		t.Errorf("a resume refused for room claimed its generation: %t, %v", claimed, err)
	}

	held()

	// HELD WHILE IT STARTS, read at its guest's wake.
	var during int64

	r.guest.mu.Lock()
	r.guest.onWake = func() {
		r.p.suspendRoom.mu.Lock()
		during = r.p.suspendRoom.scratch
		r.p.suspendRoom.mu.Unlock()
	}
	r.guest.mu.Unlock()

	if _, err := r.p.ResumeWorkspace(t.Context(), aResumeSpec(t), r.ev, hexSealer{}); err != nil {
		t.Fatalf("the resume asked again once the room was given back: %v", err)
	}

	if during != int64(need) {
		t.Errorf("the resume held %d bytes of scratch while it started, want its own %d", during, need)
	}

	if r.p.suspendRoom.scratch != 0 || r.p.suspendRoom.sealed != 0 {
		t.Errorf("the resume left %d and %d bytes held", r.p.suspendRoom.scratch, r.p.suspendRoom.sealed)
	}
}

// EVERY CALL THAT NAMES A VMM BY ITS PID IS HANDED THE JAIL'S OWN PROOF OF IT (#1687): the scratch's
// mount, the VMM's view and the undo's unmount each refuse a process that is not the jail's VMM, as a
// pidfd opened on a reused pid would name.
func TestEveryCallNamingAVMMByPidIsHandedItsJailsProof(t *testing.T) {
	t.Parallel()

	h, _, vmm, _, mounts := suspendTestHarness(t)

	// A CAPTURE THE VMM REFUSES, so the scratch is mounted, seen, and unmounted by the undo.
	vmm.v.mu.Lock()
	vmm.v.refuse = map[string]string{"/snapshot/create": "no room on the scratch"}
	vmm.v.mu.Unlock()

	if _, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	}); !errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("a suspension whose capture failed = %v, want undone", err)
	}

	mounts.mu.Lock()
	defer mounts.mu.Unlock()

	if len(mounts.calls) < 2 {
		t.Fatalf("the VMM's namespace was asked %q, want its scratch mounted and unmounted", mounts.calls)
	}

	if len(mounts.unproved) != 0 {
		t.Errorf("calls handed a proof that accepts a process no jail runs: %q", mounts.unproved)
	}
}
