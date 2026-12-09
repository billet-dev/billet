package firecracker

import (
	"errors"
	"os"
	"testing"

	"github.com/junioryono/billet/internal/provider"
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
