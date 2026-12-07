package firecracker

import (
	"slices"
	"testing"
)

// A CAPTURE SAYS THE REVISION ITS GOLDEN'S FORKS PROVE, AS ITS BUILDER'S GUEST SAID IT AT ITS HOLD
// (#1321), asked once, before the pause; a guest whose billet predates the question answers none,
// and the capture publishes its golden all the same, its revision could-not-tell.
func TestACaptureSaysTheRevisionItsGuestSaid(t *testing.T) {
	t.Parallel()

	for name, says := range map[string]int{"a guest that says it": 12, "an older guest": 0} {
		h := newHarness(t)
		h.launchGolden(t)

		h.hold.mu.Lock()
		h.hold.says = says
		h.hold.mu.Unlock()

		ev, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)
		if err != nil {
			t.Fatalf("%s: Capture: %v", name, err)
		}

		if ev.BarrierRevision != says {
			t.Errorf("%s: the capture says revision %d, want %d", name, ev.BarrierRevision, says)
		}

		h.hold.mu.Lock()
		asked := slices.Clone(h.hold.asked)
		h.hold.mu.Unlock()

		// ASKED ONCE, EVEN OF A GUEST THAT ANSWERS NONE, which would answer none on every ask.
		if n := countOf(asked, "revision "+theInstance); n != 1 {
			t.Errorf("%s: the guest was asked its revision %d times (%v), want once", name, n, asked)
		}
	}
}

// countOf is how many of list are s.
func countOf(list []string, s string) int {
	n := 0

	for _, l := range list {
		if l == s {
			n++
		}
	}

	return n
}
