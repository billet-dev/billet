package firecracker

import (
	"errors"
	"log/slog"
	"strings"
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

// THE CGROUP PATH COUNTS A GUEST THAT ENDED FIRST, AND ONLY THAT (#2260): a Destroy that finds its
// VMM's cgroup already emptied says the guest ended before billet stopped it, killing nothing; one
// that kills a running guest says nothing; and one retried after billet's own kill finds billet's
// mark and says nothing either.
func TestTheCgroupPathCountsAGuestThatEndedFirst(t *testing.T) {
	t.Parallel()

	logged := func() (*harness, *syncBuffer) {
		var logs syncBuffer

		h := newHarness(t, WithLogger(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))

		return h, &logs
	}

	kills := func(h *harness) int {
		h.mu.Lock()
		defer h.mu.Unlock()

		if c := h.cgroups[theInstance]; c != nil {
			return c.kills
		}

		return -1
	}

	// ENDED FIRST: its VMM gone by itself, its cgroup emptied, before any Destroy.
	ended, endedLogs := logged()
	_, vmm := ended.launch(t)
	vmm.stop()

	if _, err := ended.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy of a guest that ended first: %v", err)
	}

	if !strings.Contains(endedLogs.String(), endedFirstWarning) {
		t.Errorf("a guest whose VMM had ended was not counted as ended first:\n%s", endedLogs.String())
	}

	// STOPPED BY BILLET: running, killed by its cgroup.
	running, runningLogs := logged()
	running.launch(t)

	h := running
	h.mu.Lock()
	c := h.cgroups[theInstance]
	h.mu.Unlock()

	if _, err := running.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy of a running guest: %v", err)
	}

	h.mu.Lock()
	killed := c.kills
	h.mu.Unlock()

	if killed != 1 || strings.Contains(runningLogs.String(), endedFirstWarning) {
		t.Errorf("a running guest billet stopped: killed %d times, logged:\n%s", killed, runningLogs.String())
	}

	// RETRIED AFTER BILLET'S KILL: the first Destroy kills and fails on the root disk, keeping the
	// jail; the retry finds the cgroup emptied, and billet's mark.
	retried, retriedLogs := logged()
	retried.launch(t)
	retried.disk.discardErr = errors.New("rbd: timed out")

	if _, err := retried.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("a destroy whose root disk could not be discarded answered")
	}

	if n := kills(retried); n != 1 {
		t.Fatalf("the first Destroy killed the cgroup %d times, want once", n)
	}

	retried.disk.discardErr = nil

	if _, err := retried.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("the retried Destroy: %v", err)
	}

	if strings.Contains(retriedLogs.String(), endedFirstWarning) {
		t.Errorf("a destroy after billet's own kill counted the guest as ended first:\n%s", retriedLogs.String())
	}
}
