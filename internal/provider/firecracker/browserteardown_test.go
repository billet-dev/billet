package firecracker

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/provider"
)

// A SESSION'S TEARDOWN IS HELD TO THE SESSION ITS RESTORE RECORDED (#1138), as its launch's is: under
// the lease's lock that stops it, an instance recorded as another session's is left running, and its
// jail with it; a teardown naming no session is refused before anything; and one naming its own
// session stops it.
func TestABrowserSessionsTeardownIsHeldToTheSessionItsRestoreRecorded(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := launchBrowser(t, h, aBrowserSpec(), want); err != nil {
		t.Fatalf("LaunchBrowser: %v", err)
	}

	const another = "0123456789abcdef0123456789abcdef"

	for name, session := range map[string]string{"another session's": another, "no session": "not-a-session"} {
		teardown, err := h.p.DestroyBrowser(t.Context(), theInstance, session)
		if !errors.Is(err, provider.ErrNotWorkspace) || teardown != provider.TeardownRequested {
			t.Errorf("a teardown naming %s answered %v, %v, want it refused, nothing stopped", name, teardown, err)
		}

		if _, found, err := h.p.findJail(theInstance); err != nil || !found {
			t.Errorf("a teardown naming %s left no jail: found %v, %v", name, found, err)
		}

		if inst, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found || !inst.Running {
			t.Errorf("a teardown naming %s left the session's VMM %+v, found %v, %v; want it running", name, inst,
				found, err)
		}
	}

	teardown, err := h.p.DestroyBrowser(t.Context(), theInstance, theSession)
	if err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("a teardown naming its own session answered %v, %v, want it stopped", teardown, err)
	}

	if _, found, err := h.p.findJail(theInstance); err != nil || found {
		t.Errorf("a stopped session left its jail: found %v, %v", found, err)
	}
}
