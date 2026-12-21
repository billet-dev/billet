package firecracker

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/provider"
)

// keptBuild is a golden build whose launch failed after its first clone was asked, its next generation refused
// past its reservation, on a store that cannot discard: its jail kept, as rootholdlaunch_test.go stages it.
func keptBuild(t *testing.T) (*harness, provider.Spec) {
	t.Helper()

	h := newHarness(t)
	h.disk.resolved, h.disk.resolvedAfter = "ubuntu-2404-x64@g1", "ubuntu-2404-x64@g2"
	h.disk.cloneGone = 1
	h.disk.generationBytes = map[string]int64{"ubuntu-2404-x64@g1": 1 << 30, "ubuntu-2404-x64@g2": 30 << 30}
	h.disk.discardErr = errors.New("the store is unreachable")

	spec := aGoldenBuild()
	spec.Image = "ubuntu-2404-x64@verified"
	spec.RootHeld, spec.RootReserved, spec.ExpectedStore = true, 20<<30, "ceph:fake/billet-cache"

	if _, err := h.p.Launch(t.Context(), spec); err == nil {
		t.Fatal("the build launched, want it refused past its reservation")
	}

	if _, found, err := h.p.Find(t.Context(), spec.Name); err != nil || !found {
		t.Fatalf("the refused build is found %t (%v), want its jail kept, or this proves nothing", found, err)
	}

	return h, spec
}

// WHAT A GOLDEN BUILD'S FAILED LAUNCH KEPT IS ENDED ONCE ITS STORE DISCARDS, AND THE BUILD LAUNCHES AGAIN (#2383):
// refused while the store cannot discard, its jail left; then ended, its root discarded, nothing left, and a
// launch of the same name, its generation now within its reservation, starts.
func TestWhatAFailedBuildKeptIsEndedOnceItsStoreDiscards(t *testing.T) {
	t.Parallel()

	h, spec := keptBuild(t)

	if err := h.p.EndFailedBuild(t.Context(), spec.Name); err == nil || errors.Is(err, errVMMMayRun) ||
		errors.Is(err, errBuildCaptured) || errors.Is(err, errNotABuild) ||
		!strings.Contains(err.Error(), "the store is unreachable") {
		t.Fatalf("EndFailedBuild while its store cannot discard = %v, want its discard refused", err)
	}

	if _, found, err := h.p.Find(t.Context(), spec.Name); err != nil || !found {
		t.Fatalf("after a refused end the build is found %t (%v), want its jail still kept", found, err)
	}

	h.disk.mu.Lock()
	h.disk.discardErr = nil
	before := len(h.disk.discarded)
	h.disk.mu.Unlock()

	if err := h.p.EndFailedBuild(t.Context(), spec.Name); err != nil {
		t.Fatalf("EndFailedBuild once its store discards = %v, want what it kept ended", err)
	}

	h.disk.mu.Lock()
	discarded := slices.Clone(h.disk.discarded[before:])
	h.disk.mu.Unlock()

	if len(discarded) == 0 {
		t.Error("the end discarded nothing of the build's root")
	}

	if _, found, err := h.p.Find(t.Context(), spec.Name); err != nil || found {
		t.Fatalf("after its end the build is found %t (%v), want nothing left", found, err)
	}

	h.disk.mu.Lock()
	h.disk.generationBytes["ubuntu-2404-x64@g2"] = 1 << 30
	h.disk.mu.Unlock()

	h.launchSpec(t, spec)
}

// A GOLDEN BUILD WHOSE VMM MAY BE THERE, OR WHOSE CAPTURE WAS ASKED, IS NEVER ENDED BY A START (#2383): its
// VMM runs, or is paused for its capture, and what it captured is its golden's.
func TestABuildThatRunsOrWasCapturedIsNeverEndedByAStart(t *testing.T) {
	t.Parallel()

	running := newHarness(t)
	running.launchGolden(t)

	if err := running.p.EndFailedBuild(t.Context(), theInstance); !errors.Is(err, errVMMMayRun) {
		t.Errorf("EndFailedBuild of a running build = %v, want %v", err, errVMMMayRun)
	}

	if inst, found, err := running.p.Find(t.Context(), theInstance); err != nil || !found || !inst.Running {
		t.Errorf("after the refused end the running build is %+v found %t (%v), want it running still", inst,
			found, err)
	}

	// A CAPTURE ASKED, ITS VMM SINCE ENDED: the capture alone refuses.
	captured := newHarness(t)
	captured.launchGolden(t)

	captured.disk.mu.Lock()
	captured.disk.snapshotLost = true
	captured.disk.mu.Unlock()

	if _, err := captured.p.Capture(t.Context(), theInstance, "gold-1", theScope); err == nil {
		t.Fatal("Capture succeeded though its snapshot's answer was lost")
	}

	captured.stopVMMOf(theInstance)

	if err := captured.p.EndFailedBuild(t.Context(), theInstance); !errors.Is(err, errBuildCaptured) {
		t.Errorf("EndFailedBuild of a build whose capture was asked = %v, want %v", err, errBuildCaptured)
	}

	if _, found, err := captured.p.Find(t.Context(), theInstance); err != nil || !found {
		t.Errorf("after the refused end the captured build is found %t (%v), want it kept", found, err)
	}
}

// A JAIL THAT IS NOT A GOLDEN BUILD'S IS NEVER ENDED BY A GOLDEN BUILD'S START (#2383): one that records a
// workspace's or a browser session's state, its VMM ended, is refused.
func TestAJailThatIsNotABuildsIsNeverEndedByABuildsStart(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launchGolden(t)
	h.stopVMMOf(theInstance)

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatalf("resourcesOf: %v", err)
	}

	res.Browser = "a-session"

	if err := h.p.writeResources(j, res); err != nil {
		t.Fatalf("record a browser session's state: %v", err)
	}

	if err := h.p.EndFailedBuild(t.Context(), theInstance); !errors.Is(err, errNotABuild) {
		t.Errorf("EndFailedBuild of a browser session's jail = %v, want %v", err, errNotABuild)
	}

	if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found {
		t.Errorf("after the refused end the jail is found %t (%v), want it kept", found, err)
	}
}
