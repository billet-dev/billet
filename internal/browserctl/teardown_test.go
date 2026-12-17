package browserctl

import (
	"testing"

	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// A SESSION'S TEARDOWN NAMES ITS SESSION TO A PROCESS THAT HOLDS THE TEARDOWN TO IT (#1138), so an
// instance under its compute's name recorded as another session's is never stopped; a process below
// that wire is asked to destroy by the compute's name alone, as it always was.
func TestASessionsTeardownNamesItsSession(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		wire int
		want bool
	}{
		"at the wire that holds it": {nodeapi.VersionBrowserTeardown, true},
		"below it":                  {nodeapi.VersionBrowserTeardown - 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)

			h.wire.mu.Lock()
			h.wire.wire = c.wire
			h.wire.mu.Unlock()

			s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}

			h.pass(t)

			if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application "+h.app.ID); err != nil {
				t.Fatalf("Release: %v", err)
			}

			h.pass(t)

			destroy, _, ok := h.wire.lastOf(nodeapi.CommandWorkspaceDestroy)
			if !ok {
				t.Fatal("no destroy was sent")
			}

			want := ""
			if c.want {
				want = s.ID
			}

			if destroy.BrowserSession != want {
				t.Errorf("the destroy named the session %q, want %q", destroy.BrowserSession, want)
			}

			if got := h.session(t, s.ID); got.State != browser.StateReleased {
				t.Errorf("after its release the session reads %s, want released", got.State)
			}
		})
	}
}
