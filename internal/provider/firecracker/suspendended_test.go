package firecracker

import (
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/provider"
)

// A SUSPENSION OF A VMM PROVED ENDED IS REFUSED BEFORE ANYTHING IS TOUCHED (#1798): its guest is never
// asked and its VMM never moved, so its workspace runs on in the ledger until its controller's next look
// records it as needing recovery, rather than a suspend failing for ever on a socket nothing answers.
func TestASuspensionOfAnEndedVMMIsRefusedUntouched(t *testing.T) {
	t.Parallel()

	h, guest, vmm, _, _ := suspendTestHarness(t)
	h.p.cgroupStateFn = func(jail) (cgroupState, error) { return cgroupEmpty, nil }

	_, teardown, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), "has ended") ||
		teardown != provider.TeardownRequested {
		t.Fatalf("a suspension of an ended VMM = %v, %v; want refused for its VMM's end", teardown, err)
	}

	if asked := guest.asked(); len(asked) != 0 {
		t.Errorf("the guest of an ended VMM was asked %q", asked)
	}

	if states := vmm.since(); len(states) != 0 {
		t.Errorf("an ended VMM was moved: %q", states)
	}
}
