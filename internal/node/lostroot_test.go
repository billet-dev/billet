package node

import (
	"context"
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
}

func (h *lostRootHost) DiscardLostRoot(_ context.Context, compute string, generations []string) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.asked++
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
		want  string
	}{
		{name: "its store", cmd: nodeapi.WorkspaceCommand{Compute: compute, Store: here, Generations: gens}},
		{name: "another store", cmd: nodeapi.WorkspaceCommand{Compute: compute, Store: "ceph:fsid/pool-b", Generations: gens},
			want: "not touched here"},
		{name: "no store", cmd: nodeapi.WorkspaceCommand{Compute: compute}, want: "names no compute or no store"},
		{name: "no compute", cmd: nodeapi.WorkspaceCommand{Store: here}, want: "names no compute or no store"},
		{name: "a backend that cannot", cmd: nodeapi.WorkspaceCommand{Compute: compute, Store: here}, plain: true,
			want: "discard a root disk another host was lost with"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			host := &lostRootHost{discardingHost: &discardingHost{launchingHost: &launchingHost{
				fakeProvider: &fakeProvider{kind: config.ProviderFirecracker, live: map[string]*provider.Instance{}},
			}, store: here}}

			var backend provider.Provider = host
			if tc.plain {
				backend = host.discardingHost
			}

			a, node := newAllocatorWithHost(t)
			err := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, backend, nil).lostRootDiscard(t.Context(), tc.cmd)

			if tc.want == "" {
				if err != nil || host.asked != 1 || host.compute != compute || !slices.Equal(host.generations, gens) {
					t.Errorf("the backend was asked %d times for %s with %v (%v)", host.asked, host.compute,
						host.generations, err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), tc.want) || host.asked != 0 {
				t.Errorf("lostRootDiscard = %v after %d asks, want a refusal saying %q and none", err, host.asked, tc.want)
			}
		})
	}
}
