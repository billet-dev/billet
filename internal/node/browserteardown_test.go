package node

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
)

// sessionHost is a host whose backend holds a teardown to the session its record names (#1138).
type sessionHost struct {
	*launchingHost

	// owner is the session the instance is recorded as, and asked each session a teardown named.
	owner string
	asked []string
}

func (h *sessionHost) DestroyBrowser(ctx context.Context, id, session string) (provider.Teardown, error) {
	h.asked = append(h.asked, session)

	if session != h.owner {
		return provider.TeardownRequested, errors.New("its record names no such browser session")
	}

	return h.Destroy(ctx, id)
}

// A BROWSER SESSION'S TEARDOWN IS HELD TO ITS SESSION (#1138): a destroy naming the session the
// instance is recorded as stops it; one naming another leaves the instance as it is and answers it
// not stopped, so its charge stays; and a destroy naming none, or on a backend that cannot hold a
// teardown to a session, is the plain destroy it always was.
func TestABrowserSessionsTeardownIsHeldToItsSession(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("c", workspace.IDLength)
	owner := strings.Repeat("a", workspace.IDLength)

	for name, c := range map[string]struct {
		session    string
		holds      bool
		stopped    bool
		heldAsked  []string
		plainAsked bool
	}{
		"its own session":       {session: owner, holds: true, stopped: true, heldAsked: []string{owner}},
		"another session":       {session: strings.Repeat("b", workspace.IDLength), holds: true, heldAsked: []string{strings.Repeat("b", workspace.IDLength)}},
		"no session named":      {holds: true, stopped: true, plainAsked: true},
		"a backend that cannot": {session: owner, stopped: true, plainAsked: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			inst, err := instanceOf(compute)
			if err != nil {
				t.Fatal(err)
			}

			live := map[string]*provider.Instance{inst: {ID: inst, Name: inst, Running: true}}
			base := &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker, live: live}}

			var host provider.Provider = base

			held := &sessionHost{launchingHost: base, owner: owner}
			if c.holds {
				host = held
			}

			a, node := newAllocatorWithHost(t)
			r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy,
				nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderFirecracker, BrowserSession: c.session},
				false)

			stopped := res.Workspace != nil && res.Workspace.Stopped
			if stopped != c.stopped || (c.stopped && !res.OK) {
				t.Errorf("the destroy answered OK %v, stopped %v (%s), want stopped %v", res.OK, stopped, res.Error,
					c.stopped)
			}

			if !slices.Equal(held.asked, c.heldAsked) {
				t.Errorf("the held teardown was asked of %v, want %v", held.asked, c.heldAsked)
			}

			destroyed := slices.Contains(base.destroyed, inst)
			if destroyed != c.stopped {
				t.Errorf("the instance destroyed %v, want %v", destroyed, c.stopped)
			}

			if c.plainAsked && len(held.asked) != 0 {
				t.Errorf("a plain destroy asked the held teardown %v", held.asked)
			}
		})
	}
}
