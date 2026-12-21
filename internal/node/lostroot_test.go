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
)

// lostRootHost is a discardingHost that also discards a root another host was lost with, recording what it was asked.
type lostRootHost struct {
	*discardingHost

	compute     string
	generations []string
	asked       int

	// pinErr and idErr fail the binding to its store and the reading of it, and unbound counts discards run unbound.
	pinErr, idErr error
	unbound       int
}

func (h *lostRootHost) PinStore(ctx context.Context, _ string) (context.Context, string, error) {
	return context.WithValue(ctx, pinMark{}, true), h.store, h.pinErr
}

func (h *lostRootHost) StoreID(ctx context.Context) (string, error) {
	if h.idErr != nil {
		return "", h.idErr
	}

	return h.discardingHost.StoreID(ctx)
}

func (h *lostRootHost) DiscardLostRoot(ctx context.Context, compute string, generations []string) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.asked++

	if ctx.Value(pinMark{}) == nil {
		h.unbound++
	}

	h.compute, h.generations = compute, generations

	return nil
}

// A LOST ROOT IS DISCARDED ONLY IN THE STORE NAMED (#2336): a node on another, a command naming no store or no compute,
// and a backend that cannot, each refuse before the backend is asked.
func TestALostRootIsDiscardedOnlyInTheStoreNamed(t *testing.T) {
	t.Parallel()

	const here = "ceph:fsid/pool-a"

	compute, gens := strings.Repeat("b", 32), []string{strings.Repeat("d", 32)}

	for _, tc := range []struct {
		name  string
		cmd   nodeapi.WorkspaceCommand
		plain bool
		// pinErr and idErr fail the binding and the reading of the node's store.
		pinErr, idErr error
		want          string
	}{
		{name: "its store", cmd: nodeapi.WorkspaceCommand{Compute: compute, Store: here, Generations: gens}},
		{name: "another store", cmd: nodeapi.WorkspaceCommand{Compute: compute, Store: "ceph:fsid/pool-b", Generations: gens},
			want: "is not discarded here"},
		{name: "a store it cannot bind to", cmd: nodeapi.WorkspaceCommand{Compute: compute, Store: here, Generations: gens},
			pinErr: errors.New("no monitor answered"), want: "no monitor answered"},
		{name: "a store it cannot read", cmd: nodeapi.WorkspaceCommand{Compute: compute, Store: here, Generations: gens},
			idErr: errors.New("no monitor answered"), want: "read which store this node is on"},
		{name: "no store", cmd: nodeapi.WorkspaceCommand{Compute: compute}, want: "names no compute or no store"},
		{name: "no compute", cmd: nodeapi.WorkspaceCommand{Store: here}, want: "names no compute or no store"},
		{name: "a backend that cannot", cmd: nodeapi.WorkspaceCommand{Compute: compute, Store: here}, plain: true,
			want: "discard a root disk another host was lost with"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			host := &lostRootHost{discardingHost: &discardingHost{launchingHost: &launchingHost{
				fakeProvider: &fakeProvider{kind: config.ProviderFirecracker, live: map[string]*provider.Instance{}},
			}, store: here}, pinErr: tc.pinErr, idErr: tc.idErr}

			var backend provider.Provider = host
			if tc.plain {
				backend = host.discardingHost
			}

			a, node := newAllocatorWithHost(t)
			res := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, backend, nil).WorkspaceCommand(t.Context(),
				nodeapi.CommandLostRootDiscard, tc.cmd, false)

			if tc.want == "" {
				if !res.OK || host.asked != 1 || host.unbound != 0 || host.compute != compute || !slices.Equal(host.generations, gens) {
					t.Errorf("the backend was asked %d times, %d unbound, for %s with %v (%v)", host.asked, host.unbound,
						host.compute, host.generations, res.Error)
				}

				return
			}

			if res.OK || !strings.Contains(res.Error, tc.want) || host.asked != 0 {
				t.Errorf("the command answered %q after %d asks, want a refusal saying %q and none", res.Error, host.asked, tc.want)
			}
		})
	}
}
