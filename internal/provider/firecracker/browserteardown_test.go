package firecracker

import (
	"errors"
	"os"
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

	for name, session := range map[string]string{"another session's": another, "no session": "", "a session that is none": "not-a-session"} {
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

// A RECORD THAT NAMES NOTHING IS ENDED BY ITS SESSION'S TEARDOWN (#1138): a restore cut off before it
// recorded its session, or a jail whose record is gone, under the compute's own name, is ended as a
// plain destroy would end it, never left charged for good; a teardown naming no session is still
// refused, since such a record would otherwise be ended by it.
func TestARecordThatNamesNothingIsEndedByItsSessionsTeardown(t *testing.T) {
	t.Parallel()

	for name, cutOff := range map[string]func(t *testing.T, h *harness){
		"a restore cut off before its session": func(t *testing.T, h *harness) {
			t.Helper()

			j := h.p.jailFor(theInstance)

			res, err := resourcesOf(j)
			if err != nil {
				t.Fatal(err)
			}

			// WHAT A RESTORE HOLDS BEFORE IT RECORDS ITS SESSION: its uid and gid, its tap and its cpus.
			cut := resources{UID: res.UID, GID: res.GID, Tap: res.Tap, CPUs: "0-1"}
			if err := h.p.writeResources(j, cut); err != nil {
				t.Fatal(err)
			}
		},
		"a teardown whose jail would not go": func(t *testing.T, h *harness) {
			t.Helper()

			j := h.p.jailFor(theInstance)

			res, err := resourcesOf(j)
			if err != nil {
				t.Fatal(err)
			}

			// ITS ROOT RELEASED BY A TEARDOWN OF ITS OWN LEASE, recorded before its jail would not go.
			cut := resources{UID: res.UID, GID: res.GID, Tap: res.Tap, RootDiscarded: j.id}
			if err := h.p.writeResources(j, cut); err != nil {
				t.Fatal(err)
			}
		},
		"a jail whose record is gone": func(t *testing.T, h *harness) {
			t.Helper()

			if err := os.Remove(h.p.jailFor(theInstance).resourceFile()); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _ := checkoutHarness(t)
			want := publishWorkspaceGolden(t, h)

			if _, err := launchBrowser(t, h, aBrowserSpec(), want); err != nil {
				t.Fatalf("LaunchBrowser: %v", err)
			}

			cutOff(t, h)

			if teardown, err := h.p.DestroyBrowser(t.Context(), theInstance, ""); !errors.Is(err, provider.ErrNotWorkspace) ||
				teardown != provider.TeardownRequested {
				t.Errorf("a teardown naming no session answered %v, %v, want it refused", teardown, err)
			}

			teardown, err := h.p.DestroyBrowser(t.Context(), theInstance, theSession)
			if err != nil || teardown != provider.TeardownStopped {
				t.Fatalf("its session's teardown answered %v, %v, want it stopped", teardown, err)
			}

			if _, found, err := h.p.findJail(theInstance); err != nil || found {
				t.Errorf("the teardown left its jail: found %v, %v", found, err)
			}
		})
	}
}
