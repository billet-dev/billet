package firecracker

import (
	"testing"
)

// THE HARNESS GIVES EVERY LAUNCH ITS CGROUP, as the real jailer does (#2260), so the suite's
// teardowns take the path every real one does: a launched VMM's cgroup holds it, a Destroy ends it
// by one cgroup kill, which stops the VMM as the kernel would, and leaves the cgroup emptied and
// removed; a VMM that ends by itself leaves its cgroup empty.
func TestTheHarnessGivesEveryLaunchItsCgroup(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launch(t)
	j := h.p.jailFor(theInstance)

	if state, err := h.cgroupState(j); err != nil || state != cgroupPopulated {
		t.Fatalf("a launched VMM's cgroup = %v, %v; want it holding the VMM", state, err)
	}

	h.mu.Lock()
	c := h.cgroups[theInstance]
	h.mu.Unlock()

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	vmm.mu.Lock()
	stopped := vmm.stopped
	vmm.mu.Unlock()

	h.mu.Lock()
	kills, populated := c.kills, c.populated
	_, kept := h.cgroups[theInstance]
	h.mu.Unlock()

	if kills != 1 || populated || !stopped || kept {
		t.Fatalf("after Destroy the cgroup was killed %d times, populated %v, its VMM stopped %v, the cgroup "+
			"still there %v; want one kill, the VMM ended by it and the cgroup removed", kills, populated, stopped, kept)
	}

	// AND ONE WHOSE VMM ENDED BY ITSELF, no kill asked: emptied, never absent, as a cgroup outlives
	// its process.
	ended := newHarness(t)
	_, own := ended.launch(t)
	own.stop()

	if state, err := ended.cgroupState(ended.p.jailFor(theInstance)); err != nil || state != cgroupEmpty {
		t.Fatalf("a VMM that ended by itself left its cgroup %v, %v; want it empty", state, err)
	}
}
