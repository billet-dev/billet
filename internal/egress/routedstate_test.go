package egress

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// WHAT A HOST SAYS OF ITS WORKSPACES (#1484): one closed says why, from the closed set; one served is
// named served; and a host that has not read its tables says nothing at all.
func TestAHostSaysWhichWorkspacesItClosedAndWhy(t *testing.T) {
	t.Parallel()

	found := `{"nftables":[{"map":{"elem":[["bw-7",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
	jobs := `{"nftables":[{"map":{"elem":[[2984706057,{"jump":{"target":"dns_` + guestKey + `"}}]]}}]}`

	closedAs := func(t *testing.T, h *Host, want ClosedWhy) {
		t.Helper()

		state, ok := h.Routed()
		if !ok {
			t.Fatal("a host that read its tables said nothing of its workspaces")
		}

		if got := state.Closed[guestKey]; got != want || slices.Contains(state.Served, guestKey) {
			t.Fatalf("the workspace was said closed %q, served %v; want closed %q", got, state.Served, want)
		}
	}

	t.Run("its rules not put back", func(t *testing.T) {
		t.Parallel()

		f := newFakeNft()
		f.routedGuests, f.jobs = found, jobs

		h := aHost(t, f)
		keepFile(t, h, aWorkspace(), listed(t, "example.com"))
		h.locals = func() ([]netip.Prefix, error) { return nil, errors.New("no addresses") }
		h.Prepare(t.Context())
		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		closedAs(t, h, ClosedUnrestored)
	})

	t.Run("no record", func(t *testing.T) {
		t.Parallel()

		f := newFakeNft()
		f.routedGuests, f.jobs, f.denyHeld = found, jobs, true

		h := aHost(t, f)
		h.Prepare(t.Context())
		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		closedAs(t, h, ClosedUnread)
	})

	t.Run("a record that cannot be read", func(t *testing.T) {
		t.Parallel()

		f := newFakeNft()
		f.routedGuests, f.jobs = found, jobs

		h := aHost(t, f)
		if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(h.stateDir, guestKey+recordSuffix), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}

		h.Prepare(t.Context())
		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		closedAs(t, h, ClosedUnread)
	})

	t.Run("served", func(t *testing.T) {
		t.Parallel()

		h := aHost(t, newFakeNft())
		h.Prepare(t.Context())

		if err := h.Attach(t.Context(), aWorkspace(), listed(t, "example.com")); err != nil {
			t.Fatal(err)
		}

		state, ok := h.Routed()
		if !ok || !slices.Equal(state.Served, []string{guestKey}) || len(state.Closed) != 0 {
			t.Fatalf("a workspace attached was said %+v (%t), want served alone", state, ok)
		}
	})

	t.Run("unprepared", func(t *testing.T) {
		t.Parallel()

		if state, ok := aHost(t, newFakeNft()).Routed(); ok {
			t.Fatalf("a host that read nothing said %+v of its workspaces", state)
		}
	})
}
