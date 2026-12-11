package node

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/lease"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// A GOLDEN BUILD ITS NODE CLOSED IS ANSWERED UNFIT FOR IT (#1487): its provider's notice for the
// build's instance, which no lease or custody entry holds, is recorded and taken rather than left as
// another node's; its next poll answers unfit for the node's reason, asking its guest nothing; an
// instance named for no compute, or a notice for a reason that is not the node's, is still another's;
// and a record whose notices stopped is no longer answered, and is forgotten.
func TestAGoldenBuildItsNodeClosedIsAnsweredUnfitForIt(t *testing.T) {
	t.Parallel()

	r, host := buildRunner(t)

	clock := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return clock }

	cmd := aBuild()
	name := provider.InstanceName(cmd.Compute)

	notice := &provider.InterruptionNotice{InstanceID: name, Action: "egress-unrestored",
		Reason: lease.EgressUnrestoredReason}
	if err := r.handleInterruption(t.Context(), notice); err != nil {
		t.Fatalf("a build's notice = %v, want it taken", err)
	}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenHeld, cmd, false)
	if !res.OK || res.Workspace == nil || res.Workspace.Hold == nil ||
		res.Workspace.Hold.State != nodeapi.HoldUnfit || res.Workspace.Hold.Reason != nodeapi.UnfitEgressUnrestored {
		t.Errorf("the build's poll answered %+v (%s), want unfit for its network rules", res.Workspace, res.Error)
	}

	host.mu.Lock()
	asked := len(host.events)
	host.mu.Unlock()

	if asked != 0 {
		t.Errorf("the build's guest was asked %d times, want none", asked)
	}

	// ANOTHER'S STILL: an instance named for no compute, and a reason that is not the node's (a spot
	// warning names none).
	for what, other := range map[string]*provider.InterruptionNotice{
		"an instance named for no compute": {InstanceID: "billet-not-a-compute", Reason: lease.EgressUnrestoredReason},
		"a reason that is not the node's": {InstanceID: provider.InstanceName(strings.Repeat("d", 32)),
			Action: "terminate"},
		"a root pool's": {InstanceID: provider.InstanceName(strings.Repeat("e", 32)),
			Reason: lease.RootPoolFullReason},
	} {
		if err := r.handleInterruption(t.Context(), other); !errors.Is(err, errInterruptionNotOwned) {
			t.Errorf("%s = %v, want another node's", what, err)
		}
	}

	// NO LONGER ANSWERED once its notices stop, whatever else comes: a poll past interruptedForget
	// reads its guest.
	clock = clock.Add(interruptedForget + time.Minute)

	if got := r.interruptedFor(name); got != "" {
		t.Errorf("a build unseen for %s is still answered %q", interruptedForget+time.Minute, got)
	}

	// AND FORGOTTEN: a later notice for another compute prunes it.
	later := &provider.InterruptionNotice{InstanceID: provider.InstanceName(strings.Repeat("c", 32)),
		Reason: lease.EgressUnrestoredReason}
	if err := r.handleInterruption(t.Context(), later); err != nil {
		t.Fatal(err)
	}

	r.mu.Lock()
	_, kept := r.interrupted[name]
	r.mu.Unlock()

	if kept {
		t.Error("a build unseen past its bound was not forgotten")
	}
}
