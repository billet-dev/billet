package node

import (
	"context"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/guestagentstate"
	"github.com/billet-dev/billet/internal/guesthome"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// A removal without discard keeps what its owner's home was still to be given, as it keeps the
// checkout (#1182): its guest is asked to write the home back before anything is ended, and a
// home still not written back once the removal has waited as long as it may refuses it. The wait is
// between asks, each one bounded sync, and is the control plane's to measure.

// homeAskBound bounds the one question of whether the home's storage answers.
const homeAskBound = 5 * time.Second

// homeAsks are the computes this process has asked for their homes once already, so a removal that
// has waited as long as it may (nodeapi.KeepHome.Last) is still asked twice before it is refused.
type homeAsks struct {
	mu    sync.Mutex
	asked map[string]bool
}

// again records an ask of compute and says whether it was asked before.
func (h *homeAsks) again(compute string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	before := h.asked[compute]

	if h.asked == nil {
		h.asked = map[string]bool{}
	}

	h.asked[compute] = true

	return before
}

func (h *homeAsks) done(compute string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	delete(h.asked, compute)
}

// unwritten says whether a home unsettled for why may still be owed what its guest wrote. An
// agent that did not end leaves a home that was written back, and a guest too old to be asked,
// or with no agent service, is one nothing can be learnt of.
func unwritten(why string) bool {
	return why == provider.UnsettledSync || why == provider.UnsettledUnanswered
}

// keepHome asks the guest of instance to write its owner's home back, ending nothing, and answers
// whether the removal may go on. One whose home was not written back waits, to be asked again, or,
// once it has waited as long as it may, is refused.
func (r *Runner) keepHome(ctx context.Context, cmd nodeapi.WorkspaceCommand, instance string,
	out *nodeapi.WorkspaceResult,
) bool {
	settler, ok := r.provider.(provider.HomeSettler)
	if !ok || !r.hadHome(cmd) {
		return true
	}

	err := settler.SyncHome(ctx, instance)

	why := provider.UnsettledWhy(err)
	if !unwritten(why) {
		r.homeAsks.done(cmd.Compute)

		return true
	}

	if again := r.homeAsks.again(cmd.Compute); !again || !cmd.KeepHome.Last {
		r.log.Info("a removal waits for its workspace's home to be written back", "compute", cmd.Compute,
			"workspace", cmd.Workspace, "reason", why, "error", err)

		out.HomeWaiting = true

		return false
	}

	r.homeAsks.done(cmd.Compute)

	// AN AGENT AN EARLIER ASK ENDED, its process gone before it was started again, is started now:
	// its guest knows whether one is owed, and a guest that answers nothing says nothing of it.
	r.startAgentAgain(ctx, cmd, instance, out)

	if why == provider.UnsettledUnanswered {
		out.AgentNotRestarted = false
	}

	r.homeKept(ctx, cmd, instance, out)

	return false
}

// homeKept refuses cmd's removal for its home, in out, by whether the home's storage answers.
func (r *Runner) homeKept(ctx context.Context, cmd nodeapi.WorkspaceCommand, instance string,
	out *nodeapi.WorkspaceResult,
) {
	out.HomeKept = nodeapi.HomeKeptUnsettled
	if r.homeUnreachable(ctx, instance) {
		out.HomeKept = nodeapi.HomeKeptUnreachable
	}

	r.log.Warn("a removal was refused: its workspace's owner's home was not written back", "compute", cmd.Compute,
		"workspace", cmd.Workspace, "why", out.HomeKept)
}

// homeUnreachable says whether instance's guest's kernel says the home's storage does not answer
// (#1158); anything it does not say is no.
func (r *Runner) homeUnreachable(ctx context.Context, instance string) bool {
	dialer, ok := r.provider.(provider.GuestDialer)
	if !ok {
		return false
	}

	ctx, cancel := context.WithTimeout(ctx, homeAskBound)
	defer cancel()

	stream, err := dialer.DialGuest(ctx, instance, guestagentstate.Port)
	if err != nil {
		return false
	}
	defer func() { _ = stream.Close() }()

	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()

	if err := guestagentstate.AskHome(stream); err != nil {
		return false
	}

	said, err := guesthome.ReadAnswer(stream)

	return err == nil && said.State == guesthome.StateNotAnswering
}
