package node

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
)

// keepingHost is a discardingHost that also discards a workspace's generations alone, recording
// which generations it was asked to.
type keepingHost struct {
	*discardingHost

	generations       []string
	workspace, volume string
}

func (h *keepingHost) DiscardGenerations(_ context.Context, workspace, volume string, generations []string) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.generations = append(h.generations, generations...)
	h.workspace, h.volume = workspace, volume

	return nil
}

// A DISCARD KEEPING ITS CHECKOUT DISCARDS ITS GENERATIONS ALONE (#1688): on a backend that can, the
// generations named and never the checkout; on one that cannot, nothing at all, since the checkout
// is what a recovery starts its workspace on again.
func TestADiscardKeepingItsCheckoutNeverDiscardsIt(t *testing.T) {
	t.Parallel()

	const here = "ceph:fsid/pool-a"

	discarding := func() *discardingHost {
		return &discardingHost{launchingHost: &launchingHost{
			fakeProvider: &fakeProvider{kind: config.ProviderFirecracker, live: map[string]*provider.Instance{}},
		}, store: here}
	}

	cmd := aLaunch()
	cmd.Store, cmd.KeepVolume = here, true
	cmd.Generations = []string{strings.Repeat("d", 32)}

	keeper := &keepingHost{discardingHost: discarding()}

	a, node := newAllocatorWithHost(t)

	if err := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, keeper, nil).workspaceDiscard(
		t.Context(), cmd); err != nil {
		t.Fatalf("a discard keeping its checkout: %v", err)
	}

	if keeper.discarded != 0 || !slices.Equal(keeper.generations, cmd.Generations) ||
		keeper.workspace != cmd.Workspace || keeper.volume != cmd.Volume {
		t.Errorf("the checkout was discarded %d times and the generations %q, want none and %q", keeper.discarded,
			keeper.generations, cmd.Generations)
	}

	plain := discarding()

	a, node = newAllocatorWithHost(t)

	err := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, plain, nil).workspaceDiscard(t.Context(), cmd)
	if err == nil || plain.discarded != 0 {
		t.Errorf("a backend that cannot keep the checkout discarded it %d times (%v), want refused", plain.discarded,
			err)
	}
}
