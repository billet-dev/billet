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
// home that is not within homeWaitsFor refuses the removal.

const (
	// homeWaitsFor is how long a removal waits, from its first ask, for its home to be written
	// back. The wait is between asks: each ask is one bounded sync, and the plane's next pass is
	// the next one, so no other workspace waits on it.
	homeWaitsFor = 30 * time.Second
	// homeWaitForgets is how long after its last ask a wait is another removal's.
	homeWaitForgets = 2 * time.Minute
	// homeAskBound bounds the one question of whether the home's storage answers.
	homeAskBound = 5 * time.Second
)

// homeWaits are the removals waiting for their homes, by compute. In memory only: a node process
// started meanwhile waits afresh.
type homeWaits struct {
	mu    sync.Mutex
	waits map[string]homeWait
	// lasts replaces homeWaitsFor: a test's.
	lasts time.Duration
}

type homeWait struct{ first, last time.Time }

// past records an ask of compute at now whose home was not written back, and says whether its
// removal has waited as long as it may.
func (w *homeWaits) past(compute string, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	for c, wait := range w.waits {
		if now.Sub(wait.last) > homeWaitForgets {
			delete(w.waits, c)
		}
	}

	lasts := w.lasts
	if lasts == 0 {
		lasts = homeWaitsFor
	}

	wait, waiting := w.waits[compute]
	if !waiting {
		wait.first = now
	}

	wait.last = now

	if now.Sub(wait.first) >= lasts {
		delete(w.waits, compute)

		return true
	}

	if w.waits == nil {
		w.waits = map[string]homeWait{}
	}

	w.waits[compute] = wait

	return false
}

func (w *homeWaits) done(compute string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	delete(w.waits, compute)
}

// unwritten says whether a home unsettled for why may still be owed what its guest wrote. An
// agent that did not end leaves a home that was written back, and a guest too old to be asked,
// or with no agent service, is one nothing can be learnt of.
func unwritten(why string) bool {
	return why == provider.UnsettledSync || why == provider.UnsettledUnanswered
}

// keepHome asks the guest of instance to write its owner's home back, ending nothing, and
// answers true for a removal that waits, to be asked again. One that waited as long as it may is
// refused in out.
func (r *Runner) keepHome(ctx context.Context, cmd nodeapi.WorkspaceCommand, instance string,
	out *nodeapi.WorkspaceResult,
) bool {
	settler, ok := r.provider.(provider.HomeSettler)
	if !ok || !r.hadHome(cmd) {
		return false
	}

	err := settler.SyncHome(ctx, instance)

	why := provider.UnsettledWhy(err)
	if !unwritten(why) {
		r.homeWaits.done(cmd.Compute)

		return false
	}

	if !r.homeWaits.past(cmd.Compute, time.Now()) {
		r.log.Info("a removal waits for its workspace's home to be written back", "compute", cmd.Compute,
			"workspace", cmd.Workspace, "reason", why, "error", err)

		return true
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
