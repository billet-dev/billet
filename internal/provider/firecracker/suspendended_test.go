package firecracker

import (
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/provider"
)

// A SUSPENSION OF A VMM PROVED ENDED IS REFUSED BEFORE ANYTHING IS TOUCHED, SAYING SO (#1798): its guest
// is never asked, its VMM never moved and no generation made, and its refusal says its VMM ended, so its
// workspace is recorded as needing recovery, rather than a suspend failing for ever on a dead socket.
func TestASuspensionOfAnEndedVMMIsRefusedUntouched(t *testing.T) {
	t.Parallel()

	h, guest, vmm, _, _ := suspendTestHarness(t)
	h.p.cgroupStateFn = func(jail) (cgroupState, error) { return cgroupEmpty, nil }

	_, teardown, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendAborted) || !errors.Is(err, provider.ErrSuspendVMMEnded) ||
		teardown != provider.TeardownRequested {
		t.Fatalf("a suspension of an ended VMM = %v, %v; want refused for its VMM's end", teardown, err)
	}

	// NOTHING OF A GENERATION IS MADE.
	if entries, err := os.ReadDir(h.p.generationsDir); err != nil || len(entries) != 0 {
		t.Errorf("the generations directory holds %d entries (%v), want none", len(entries), err)
	}

	if asked := guest.asked(); len(asked) != 0 {
		t.Errorf("the guest of an ended VMM was asked %q", asked)
	}

	if states := vmm.since(); len(states) != 0 {
		t.Errorf("an ended VMM was moved: %q", states)
	}
}

// A SUSPENSION WHOSE VMM ENDED BEFORE ITS RECORD IS UNDONE OF ITS STORAGE ALONE, SAYING SO (#1800):
// its scratch, sealed files and snapshots are removed, nothing is asked of its VMM or its guest, and
// the abort says its VMM ended, rather than a suspend failing for ever on a socket nothing answers.
func TestASuspensionWhoseVMMEndedBeforeItsRecordIsUndoneOfItsStorage(t *testing.T) {
	t.Parallel()

	h, guest, vmm, host, mounts := suspendTestHarness(t)
	suspensionLeftWithItsScratch(t, h)

	// THEN ITS VMM ENDS: its cgroup empties, and its namespace, the scratch's mount with it, is not
	// yet gone, so its mapping is busy and the undo cannot be proved.
	h.p.cgroupStateFn = func(jail) (cgroupState, error) { return cgroupEmpty, nil }

	guestBefore, mountsBefore, vmmBefore := len(guest.asked()), len(mounts.asked()), len(vmm.since())

	_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if err == nil || errors.Is(err, provider.ErrSuspendAborted) || errors.Is(err, provider.ErrSuspendVMMEnded) {
		t.Fatalf("an undo of an ended VMM whose scratch is still mounted = %v, want could-not-tell", err)
	}

	if res, err := resourcesOf(h.p.jailFor(theInstance)); err != nil || res.Scratch == nil || res.Suspend == nil {
		t.Fatalf("a busy scratch's undo left %+v, %v; want the suspension and its scratch recorded", res, err)
	}

	// ITS NAMESPACE GONE, the suspension asked again is undone of its storage alone.
	h.p.cgroupStateFn = func(jail) (cgroupState, error) {
		mounts.vmmEnded()

		return cgroupEmpty, nil
	}

	_, _, err = h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendAborted) || !errors.Is(err, provider.ErrSuspendVMMEnded) {
		t.Fatalf("a suspension asked again after its VMM ended = %v, want aborted for its VMM's end", err)
	}

	if host.index(dmsetupBinary, "remove", "--retry", scratchMapperPrefix+theLease) < 0 {
		t.Error("the scratch of an ended VMM was not removed")
	}

	if got := guest.asked(); len(got) != guestBefore {
		t.Errorf("the guest of an ended VMM was asked %q", got[guestBefore:])
	}

	if got := mounts.asked(); len(got) != mountsBefore {
		t.Errorf("an ended VMM's namespace was asked %q", got[mountsBefore:])
	}

	if got := vmm.since(); len(got) != vmmBefore {
		t.Errorf("an ended VMM was moved: %q", got[vmmBefore:])
	}

	assertUndone(t, h)
}

// A PAUSE WHOSE ANSWER WAS LOST ON A VMM THAT THEN ENDED IS UNDONE IN ONE ASK (#1800): an ended VMM
// lands no pause, so nothing is kept to undo again, and the abort says its VMM ended.
func TestALostPauseOfAVMMThatEndedIsUndoneAtOnce(t *testing.T) {
	t.Parallel()

	h, guest, vmm, _, mounts := suspendTestHarness(t)

	vmm.v.mu.Lock()
	vmm.v.dropPauseAnswer = true
	vmm.v.mu.Unlock()

	// ITS CGROUP EMPTIES ONCE ITS PAUSE WAS ASKED: a VMM that died under it, its namespace with it.
	h.p.cgroupStateFn = func(jail) (cgroupState, error) {
		if len(vmm.since()) > 0 {
			mounts.vmmEnded()

			return cgroupEmpty, nil
		}

		return cgroupPopulated, nil
	}

	_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendAborted) || !errors.Is(err, provider.ErrSuspendVMMEnded) {
		t.Fatalf("a lost pause of a VMM that ended = %v, want aborted for its VMM's end at once", err)
	}

	if states := vmm.since(); slices.Contains(states, "Resumed") {
		t.Errorf("an ended VMM was resumed: %q", states)
	}

	if asked := guest.asked(); len(asked) != 1 {
		t.Errorf("the guest of an ended VMM was asked %q, want its suspend alone", asked)
	}

	assertUndone(t, h)
}

// suspensionLeftWithItsScratch leaves h's suspension recorded with its scratch kept: its first undo
// cannot find its VMM, and every later ask of its process fails.
func suspensionLeftWithItsScratch(t *testing.T, h *harness) {
	t.Helper()

	h.p.scratchMounted = func(string, string, string) error { return errors.New("another filesystem") }

	var asked int

	h.p.vmmProcess = func(jail) (int, error) {
		asked++
		if asked > 1 {
			return 0, errors.New("its process could not be read")
		}

		return theVMMPID, nil
	}

	if _, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	}); err == nil || errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("the first undo = %v, want could-not-tell", err)
	}

	if res, err := resourcesOf(h.p.jailFor(theInstance)); err != nil || res.Scratch == nil || res.Suspend == nil {
		t.Fatalf("the first undo left %+v, %v; want the suspension and its scratch recorded", res, err)
	}
}

// AN UNDO WHOSE VMM CANNOT BE TOLD IS NEVER ONE OF AN ENDED VMM (#1800): a socket another VMM answers
// says nothing of whether this one ended, so its scratch is kept and nothing is answered aborted.
func TestAnUndoWhoseVMMCannotBeToldIsNoEndedOne(t *testing.T) {
	t.Parallel()

	h, _, vmm, host, _ := suspendTestHarness(t)
	suspensionLeftWithItsScratch(t, h)

	vmm.v.mu.Lock()
	vmm.v.id = "billet-ffffffffffffffffffffffffffffffff"
	vmm.v.mu.Unlock()

	_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if err == nil || errors.Is(err, provider.ErrSuspendAborted) || errors.Is(err, provider.ErrSuspendVMMEnded) {
		t.Fatalf("an undo whose VMM cannot be told = %v, want could-not-tell", err)
	}

	if host.index(dmsetupBinary, "remove", "--retry", scratchMapperPrefix+theLease) >= 0 {
		t.Error("the scratch of a VMM that cannot be told was removed")
	}

	if res, err := resourcesOf(h.p.jailFor(theInstance)); err != nil || res.Scratch == nil || res.Suspend == nil {
		t.Errorf("the jail no longer records the scratch and the suspension: %+v, %v", res, err)
	}
}

// AN ENDED VMM IS SAID ENDED HOWEVER ITS STORE ANSWERS (#2369): what binds a suspension to the store its root
// was made in is asked only after the checks that read this host alone, so a cluster that cannot be read hides
// no VMM proved ended, and its workspace is still recorded as needing recovery.
func TestAnEndedVMMIsSaidEndedWhateverItsStoreAnswers(t *testing.T) {
	t.Parallel()

	h, _, _, _, _ := suspendTestHarness(t)
	h.p.cgroupStateFn = func(jail) (cgroupState, error) { return cgroupEmpty, nil }

	h.disk.mu.Lock()
	h.disk.rootStoreErr = errors.New("ceph: read the monitor map: timed out")
	h.disk.mu.Unlock()

	_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendVMMEnded) {
		t.Fatalf("a suspension of an ended VMM, its store unreadable, = %v; want refused for its VMM's end", err)
	}
}
