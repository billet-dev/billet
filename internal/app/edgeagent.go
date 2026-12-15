package app

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/guestagentstate"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/workspace"
)

// guestReader asks a running workspace's guest one question over its node's relay channel,
// a stream of kind whose answer parse reads: what its coding agent is doing (#1324, the
// agentReader), or what became of its repository's setup (#1588, the setupReader). The
// node writes the one request the guest's service answers, and what comes back is the
// guest's word, read here strictly and bounded, and shown only as its. It decides nothing
// here; a scheduled run may end on the agent's (#1321).
//
// A READ NEVER FAILS OR HOLDS A WORKSPACE'S SHOW: anything it cannot read is an unknown
// read with a reason from a closed set (unknown), never an error and never an agent that is
// not running nor a setup that did not run, and every reader is answered by its read's
// deadline whatever the read itself is still waiting on. Reads of one compute within agentReadFresh share one answer, and
// reads made while one is asked wait on it, so viewers that poll a workspace ask its guest
// once; at most agentAsksAtOnce computes are asked at once.
type guestReader[T any] struct {
	computes checkoutComputes
	plane    previewStreams
	// kind is the stream asked, parse what reads its answer, unknown an unknown read for a
	// reason, and why the reason an answer is unknown for, "" for one read.
	kind    nodeapi.StreamKind
	parse   func(io.Reader) T
	unknown func(why apiwire.AgentWhy) T
	why     func(T) apiwire.AgentWhy
	// wait bounds one read, agentReadWait when zero; fresh is how long an answer is shared,
	// agentReadFresh when zero; a test sets both, and the clock.
	wait  time.Duration
	fresh time.Duration
	now   func() time.Time

	mu       sync.Mutex
	answered map[string]guestAnswer[T]
	asking   map[string]*guestAsk[T]
}

// agentReader is the reader of a workspace's coding agent's state (#1324).
type agentReader = guestReader[api.AgentState]

// agentAnswer is one compute's last read of its agent.
type agentAnswer = guestAnswer[api.AgentState]

// guestAnswer is one compute's last read, and when it was made.
type guestAnswer[T any] struct {
	state T
	at    time.Time
}

// guestAsk is a read under way, which every reader of its compute waits on until its
// deadline.
type guestAsk[T any] struct {
	done     chan struct{}
	state    T
	deadline time.Time
	// stale is a read begun before its compute was forgotten (#1462): what it finds is what the agent
	// did before a start its guest accepted, which is nobody's to keep, and no reader joins it.
	stale bool
}

const (
	// agentReadWait bounds one read: the relay's open and the guest's one line, which its
	// own bound limits, short, since a person's show waits on it.
	agentReadWait = 3 * time.Second
	// agentReadFresh is how long one read answers every reader of its compute.
	agentReadFresh = 2 * time.Second
	// agentBackOff is how many times agentReadFresh an unreachable answer is kept: a guest or
	// node that could not answer within the bound is asked again only after it, so a show
	// polled, or a guest holding its stream past every deadline, costs a read that rarely.
	agentBackOff = 5
	// agentAnswersKept bounds the answers kept.
	agentAnswersKept = 256
	// agentAsksAtOnce bounds the computes asked at once.
	agentAsksAtOnce = 64
)

// newAgentReader is the agent's reader over the ledger's computes and the plane's relay.
func newAgentReader(computes checkoutComputes, plane previewStreams) *agentReader {
	return &agentReader{computes: computes, plane: plane, kind: nodeapi.StreamWorkspaceAgent, parse: parseAgent,
		unknown: unknownAgent, why: func(s api.AgentState) apiwire.AgentWhy { return s.Why }, now: time.Now,
		answered: map[string]agentAnswer{}, asking: map[string]*guestAsk[api.AgentState]{}}
}

// freshness is how long one read answers every reader of its compute.
func (r *guestReader[T]) freshness() time.Duration {
	if r.fresh > 0 {
		return r.fresh
	}

	return agentReadFresh
}

// lifetime is how long state answers every reader of its compute: unreachable backs off.
func (r *guestReader[T]) lifetime(state T) time.Duration {
	if r.why(state) == apiwire.AgentWhyUnreachable {
		return agentBackOff * r.freshness()
	}

	return r.freshness()
}

// bound is how long one read may take.
func (r *guestReader[T]) bound() time.Duration {
	if r.wait > 0 {
		return r.wait
	}

	return agentReadWait
}

// unknownAgent is an unknown read for why.
func unknownAgent(why apiwire.AgentWhy) api.AgentState {
	return api.AgentState{Read: apiwire.AgentUnknown, Why: why, ReportedBy: apiwire.AgentReportedByGuest}
}

// read is what ws's guest answers, or why that is unknown.
func (r *guestReader[T]) read(ctx context.Context, ws workspace.Workspace) T {
	if ws.State != workspace.StateRunning || ws.CurrentCompute == "" {
		return r.unknown(apiwire.AgentWhyStarting)
	}

	compute := ws.CurrentCompute

	r.mu.Lock()

	if a, ok := r.answered[compute]; ok && r.now().Sub(a.at) < r.lifetime(a.state) {
		r.mu.Unlock()

		return a.state
	}

	ask, under := r.asking[compute]
	if under && ask.stale {
		// A READ FROM BEFORE A START ITS GUEST ACCEPTED answers nobody: asked again once it ends.
		r.mu.Unlock()

		return r.unknown(apiwire.AgentWhyBusy)
	}

	if !under {
		// AS MANY COMPUTES ASKED AT ONCE AS THE BOUND, and a reader past it is answered at
		// once: each read holds a relay stream and a goroutine until its own bound.
		if len(r.asking) >= agentAsksAtOnce {
			r.mu.Unlock()

			return r.unknown(apiwire.AgentWhyBusy)
		}

		// ONE DEADLINE, the read's and every reader's: what the read finds after it is
		// nobody's answer.
		ask = &guestAsk[T]{done: make(chan struct{}), deadline: time.Now().Add(r.bound())}
		r.asking[compute] = ask

		// ITS OWN BOUND, NOT ITS CALLER'S: a reader that went away never ends the read the
		// others wait on, and the read never outlives its own bound.
		go r.ask(context.WithoutCancel(ctx), compute, ask)
	}

	r.mu.Unlock()

	// EVERY READER IS ANSWERED BY THE READ'S DEADLINE, even one whose read waits on a relay
	// that does not honour its context.
	timer := time.NewTimer(time.Until(ask.deadline))
	defer timer.Stop()

	select {
	case <-ask.done:
		return ask.state
	case <-timer.C:
		return r.unknown(apiwire.AgentWhyUnreachable)
	case <-ctx.Done():
		return r.unknown(apiwire.AgentWhyUnreachable)
	}
}

// forget drops compute's answer kept, so its next read asks its guest (#1462): a start its guest
// has just accepted is never shown as what the agent did before it. A read under way answers its
// own readers, and keeps nothing for anyone after.
func (r *guestReader[T]) forget(compute string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.answered, compute)

	if ask, under := r.asking[compute]; under {
		ask.stale = true
	}
}

// ask reads compute's agent once, by its deadline, records the answer for its readers, and
// lets them go. AN ANSWER FOUND AFTER THE DEADLINE IS NOBODY'S: every reader was answered
// unknown at it, and it is not given; unreachable is kept in its place, so a guest that
// holds its stream past every deadline is asked again only once the answer is stale.
func (r *guestReader[T]) ask(ctx context.Context, compute string, ask *guestAsk[T]) {
	ctx, cancel := context.WithDeadline(ctx, ask.deadline)
	defer cancel()

	state := r.safely(ctx, compute)

	// JUDGED WHEN THE READ ENDED, never when the lock was had: a lock taken past the deadline
	// says nothing of when the guest answered.
	found, observed := time.Now(), r.now()

	r.mu.Lock()
	defer r.mu.Unlock()

	// ITS SLOT IS HELD UNTIL HERE, however long the relay kept it past the deadline, so the
	// reads under way are never more than agentAsksAtOnce; a reader of this compute until
	// then is answered unknown at once.
	delete(r.asking, compute)

	if !found.Before(ask.deadline) {
		state = r.unknown(apiwire.AgentWhyUnreachable)
	}

	ask.state = state

	if !ask.stale {
		r.keep(compute, state, observed)
	}

	close(ask.done)
}

// safely is readOnce, with a panic in it answered unreachable. A PANIC HERE IS RECOVERED
// HERE: the read runs on a goroutine of its own that several readers wait on, which nothing
// else recovers, so one would end the control plane, scheduling included. What it panicked
// with is never quoted.
func (r *guestReader[T]) safely(ctx context.Context, compute string) T {
	var state T

	func() {
		defer func() {
			if recover() != nil {
				state = r.unknown(apiwire.AgentWhyUnreachable)
			}
		}()

		state = r.readOnce(ctx, compute)
	}()

	return state
}

// keep records compute's answer as observed then, its age counted from the observation,
// first letting go of every stale one and, while the answers kept are still at their
// bound, of the oldest. The caller holds mu.
func (r *guestReader[T]) keep(compute string, state T, observed time.Time) {
	now := r.now()

	if len(r.answered) >= agentAnswersKept {
		for id := range r.answered {
			if now.Sub(r.answered[id].at) >= r.lifetime(r.answered[id].state) {
				delete(r.answered, id)
			}
		}
	}

	for len(r.answered) >= agentAnswersKept {
		oldest, at := "", now
		for id := range r.answered {
			if r.answered[id].at.Before(at) || oldest == "" {
				oldest, at = id, r.answered[id].at
			}
		}

		delete(r.answered, oldest)
	}

	r.answered[compute] = guestAnswer[T]{state: state, at: observed}
}

// readOnce asks compute's guest over its node's relay, within ctx, which carries the read's
// deadline.
func (r *guestReader[T]) readOnce(ctx context.Context, compute string) T {
	cmp, err := r.computes.WorkspaceCompute(ctx, compute)
	if err != nil {
		return r.unknown(apiwire.AgentWhyUnreachable)
	}

	stream, err := r.plane.OpenNodeStream(ctx, cmp.Node, nodeapi.StreamOpen{Kind: r.kind, Compute: cmp.ID})
	if err != nil {
		return r.unknown(agentStreamWhy(err))
	}
	defer stream.Close()

	// THE READ ENDS WITH ITS BOUND, whatever the guest does: the stream is closed under it.
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()

	return r.parse(stream)
}

// parseAgent reads a guest's answer of what its agent is doing.
func parseAgent(stream io.Reader) api.AgentState {
	answer, err := guestagentstate.ReadAnswer(stream)

	switch {
	case errors.Is(err, guestagentstate.ErrMalformed):
		return unknownAgent(apiwire.AgentWhyUnreadable)
	case err != nil:
		return unknownAgent(apiwire.AgentWhyUnreachable)
	}

	return api.AgentState{Read: apiwire.AgentRead, ReportedBy: apiwire.AgentReportedByGuest,
		Session: apiwire.AgentSession(answer.Session), State: apiwire.AgentActivity(answer.State),
		Event: apiwire.AgentEvent(answer.Event), At: answer.At,
		Exit: apiwire.AgentExit(answer.Exit), Restarts: answer.Restarts, StartRequest: answer.StartRequest,
		StartOutcome: apiwire.AgentStartOutcome(answer.StartOutcome), Replaced: answer.Replaced, FinishedAttempt: answer.FinishedAttempt,
		FinishedAt: answer.FinishedAt}
}

// agentStreamWhy is a relay open's refusal in the read's closed words.
func agentStreamWhy(err error) apiwire.AgentWhy {
	switch {
	case errors.Is(err, nodeplane.ErrStreamUnknownKind), errors.Is(err, nodeplane.ErrChannelTooOld):
		return apiwire.AgentWhyNodeTooOld
	case errors.Is(err, nodeplane.ErrStreamNoListener):
		return apiwire.AgentWhyNoService
	case errors.Is(err, nodeplane.ErrStreamBusy):
		return apiwire.AgentWhyBusy
	case errors.Is(err, nodeplane.ErrStreamNotRunning):
		return apiwire.AgentWhyStarting
	default:
		return apiwire.AgentWhyUnreachable
	}
}
