package app

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
)

// agentStarter asks a running workspace's guest, over its node's relay channel, for its owner's
// start of its coding agent (#1462): the node writes the one request the stream's kind names,
// once, and what comes back is the guest's answer, read here strictly and bounded, from a closed
// set. THE STREAM CHANGES ITS GUEST, so it is opened once for each ask and never again: an ask
// whose answer was lost may have been accepted, and is said so, the agent's state showing what
// became of it before the person asks again. What becomes of an accepted start is the agent's
// state's to show.
type agentStarter struct {
	computes checkoutComputes
	plane    previewStreams
	// forget drops what the agent's state reader keeps of a compute, so the next show reads the
	// start its guest has just accepted; nil keeps it.
	forget func(compute string)
	// wait bounds one ask, agentStartWait when zero; a test shortens it.
	wait time.Duration
}

// agentStartWait bounds one ask of an owner's start: the relay's open and the guest's answer,
// which it gives before it carries the start out, within its own bound.
const agentStartWait = guestcheckout.AnswerBound + 5*time.Second

// The refusals an owner's start answers with besides the API's own and a proof's: billet's
// words, never the node's or the guest's.
var (
	refuseAgentStarting = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "a start of this workspace's agent is already under way; its agent's state shows what becomes of it"}
	refuseAgentSettling = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "this workspace's guest is settling its agent for its VM's stop; ask again once it runs on"}
	refuseAgentRestarting = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "this workspace's agent ended unexpectedly and its guest is already starting it again; its " +
			"agent's state shows what becomes of it"}
	refuseAgentRunning = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "this workspace's agent is running; ask a restart to end its session and start it again on its " +
			"conversation"}
	refuseAgentNone = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "this workspace's guest has no coding agent to start"}
	refuseAgentUntold = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: "this workspace's guest could not tell whether its agent may be started just now; try again"}
	refuseAgentGuestTooOld = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "this workspace's guest predates an owner's start of its agent; its golden is rebuilt with a " +
			"newer image"}
	refuseAgentNodeTooOld = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "this workspace's node's billet does not start an agent; an operator upgrades the node"}
	refuseAgentNoWire = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "this control plane serves no node wire, so it reaches no workspace's agent"}
	refuseAgentNotRunning = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "the workspace is not running"}
	// A task's own (#1623).
	refuseTaskWorking = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "this workspace's agent says it is working; give the task with interrupt to end what it is doing, " +
			"or once it is waiting or finished"}
	refuseTaskGuestTooOld = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "this workspace's guest predates a task for its agent; its golden is rebuilt with a newer image"}
	refuseTaskNodeTooOld = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "this workspace's node's billet does not give an agent a task; an operator upgrades the node"}
	// refuseAgentUnreached is an ask whose answer was lost, by the node or the guest: the start may
	// have been accepted and carried out, and a second ask, a restart above all, is the person's
	// once the agent's state shows none since.
	refuseAgentUnreached = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: "whether this workspace's guest accepted its agent's start could not be told: its answer was " +
			"lost on the way, and the start may be under way. The workspace's agent state shows the last start " +
			"(start_request, start_outcome); ask again only once it shows none since"}
	refuseAgentNotYetRunning = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: "the workspace's node could not prove it running yet, and asked its guest nothing; try again"}
	refuseAgentNoService = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: "the workspace's guest serves no checkout service just now: it is still starting, or its golden " +
			"predates the service and is rebuilt"}

	refuseAgentNoProof = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "this control plane cannot prove a workspace's owner, so it starts no agent"}
	refuseAgentUnrecorded = &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
		Message: "this workspace's owner was never recorded by GitHub's ids, so its agent is not started"}
	refuseAgentOwnerNotProved = &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
		Message: "GitHub no longer lets this workspace's owner write to its repository, so nobody starts its agent"}
)

// agentStartOwnerRefusals are a proof's refusals in an agent's start's words.
var agentStartOwnerRefusals = ownerRefusals{noProof: refuseAgentNoProof, unrecorded: refuseAgentUnrecorded,
	ownerNotProved: refuseAgentOwnerNotProved}

// start asks ws's guest for its owner's start of its agent, a restart when restart, and answers
// the identity it accepted the start under, or a *api.Refusal.
func (s *agentStarter) start(ctx context.Context, ws workspace.Workspace, restart bool) (string, error) {
	kind := nodeapi.StreamWorkspaceAgentStart
	if restart {
		kind = nodeapi.StreamWorkspaceAgentRestart
	}

	return s.ask(ctx, ws, nodeapi.StreamOpen{Kind: kind}, startWords)
}

// task asks ws's guest for its owner's task for its agent (#1623), and answers the identity it
// accepted the task's start under, or a *api.Refusal.
func (s *agentStarter) task(ctx context.Context, ws workspace.Workspace, t api.Task) (string, error) {
	return s.ask(ctx, ws, nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceAgentTask, Task: &nodeapi.AgentTask{
		Prompt: t.Prompt, Mode: string(t.Mode), Interrupt: t.Interrupt}}, taskWords)
}

// agentWords are the refusals an ask is worded in where a start's and a task's differ.
type agentWords struct {
	guestTooOld, nodeTooOld *api.Refusal
}

var (
	startWords = agentWords{guestTooOld: refuseAgentGuestTooOld, nodeTooOld: refuseAgentNodeTooOld}
	taskWords  = agentWords{guestTooOld: refuseTaskGuestTooOld, nodeTooOld: refuseTaskNodeTooOld}
)

// ask opens open on ws's current compute's node and reads its guest's one answer.
func (s *agentStarter) ask(ctx context.Context, ws workspace.Workspace, open nodeapi.StreamOpen, words agentWords,
) (string, error) {
	if ws.State != workspace.StateRunning || ws.CurrentCompute == "" {
		return "", refuseAgentNotRunning
	}

	cmp, err := s.computes.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil {
		return "", refuseAttachUnread
	}

	open.Compute = cmp.ID

	wait := s.wait
	if wait <= 0 {
		wait = agentStartWait
	}

	ask, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	stream, err := s.plane.OpenNodeStream(ask, cmp.Node, open)
	if err != nil {
		refused := agentStartStreamRefusal(err, words)
		if refused == refuseAgentUnreached {
			s.forgetAgent(ws.CurrentCompute)
		}

		return "", refused
	}
	defer stream.Close()

	// THE ASK ENDS WITH ITS BOUND, whatever the guest does: the stream is closed under it.
	stop := context.AfterFunc(ask, func() { _ = stream.Close() })
	defer stop()

	rep, err := guestcheckout.ReadReport(stream)
	if err != nil {
		// THE GUEST MAY HAVE ACCEPTED IT: could-not-tell, and said so, and nothing kept from before the
		// ask is shown as what the agent's state says since.
		s.forgetAgent(ws.CurrentCompute)

		return "", refuseAgentUnreached
	}

	switch {
	case rep.State == guestcheckout.Accepted:
		s.forgetAgent(ws.CurrentCompute)

		return rep.Request, nil
	case rep.State == guestcheckout.Unread && rep.Why == guestcheckout.WhyRequest:
		return "", words.guestTooOld
	case rep.State != guestcheckout.Unsettled:
		return "", refuseAgentUntold
	}

	switch rep.Why {
	case guestcheckout.WhyStarting:
		return "", refuseAgentStarting
	case guestcheckout.WhySettling:
		return "", refuseAgentSettling
	case guestcheckout.WhyRestarting:
		return "", refuseAgentRestarting
	case guestcheckout.WhyRunning:
		return "", refuseAgentRunning
	case guestcheckout.WhyNoAgent:
		return "", refuseAgentNone
	case guestcheckout.WhyWorking:
		return "", refuseTaskWorking
	default:
		return "", refuseAgentUntold
	}
}

// forgetAgent drops what the agent's state reader keeps of compute, where it keeps anything.
func (s *agentStarter) forgetAgent(compute string) {
	if s.forget != nil {
		s.forget(compute)
	}
}

// agentStartStreamRefusal is the node's answer to an agent's start's open, in billet's words: only
// one that may have reached the guest is could-not-tell whether it was accepted.
func agentStartStreamRefusal(err error, words agentWords) *api.Refusal {
	switch {
	case errors.Is(err, nodeplane.ErrStreamUnknownKind), errors.Is(err, nodeplane.ErrChannelTooOld):
		return words.nodeTooOld
	case errors.Is(err, nodeplane.ErrStreamNotFound):
		return refuseAgentNotRunning
	case errors.Is(err, nodeplane.ErrStreamNoListener):
		return refuseAgentNoService
	case errors.Is(err, nodeplane.ErrStreamNotRunning):
		return refuseAgentNotYetRunning
	default:
		return refuseAgentUnreached
	}
}

var _ api.AgentStarter = (*edgeWorkspaces)(nil)

// ProveAgentStart proves ws's owner again by GitHub's ids before its agent is started, as a
// terminal's open does: an agent reaches what the owner's credentials reach. A control plane that
// reaches no agent says so first, asking GitHub nothing.
func (e *edgeWorkspaces) ProveAgentStart(ctx context.Context, ws workspace.Workspace, shared bool) error {
	return e.proveAgentStart(ctx, e.req, ws, shared)
}

// proveAgentStart is ProveAgentStart, its owner proved by prover.
func (e *edgeWorkspaces) proveAgentStart(ctx context.Context, prover ownerProver, ws workspace.Workspace,
	shared bool,
) error {
	if e.agentStart == nil {
		return refuseAgentNoWire
	}

	// A *api.Refusal THAT IS NIL IS NO ERROR, and is never returned as one.
	refused := proveOwner(ctx, prover, ws, shared, "start the agent of", agentStartOwnerRefusals)
	if refused == nil {
		return nil
	}

	return refused
}

// StartAgent asks ws's guest for its owner's start of its agent, its owner proved already.
func (e *edgeWorkspaces) StartAgent(ctx context.Context, ws workspace.Workspace, restart bool) (string, error) {
	if e.agentStart == nil {
		return "", refuseAgentNoWire
	}

	if err := e.recordUse(ctx, ws); err != nil {
		return "", err
	}

	return e.agentStart(ctx, ws, restart)
}

// refuseUseUnrecorded is an owner's act on a workspace whose use could not be recorded.
var refuseUseUnrecorded = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
	Message: "this workspace's use could not be recorded; try again"}

// recordUse records ws as used now, before its owner's act reaches its guest: what a suspension
// asked again for its coding agent gives way to (#1682), and what its idle time is counted from. An
// act whose use could not be recorded is refused, so no retry can override it.
func (e *edgeWorkspaces) recordUse(ctx context.Context, ws workspace.Workspace) error {
	now := time.Now()
	if e.now != nil {
		now = e.now()
	}

	if err := e.a.RecordWorkspaceActivity(ctx, ws.ID, now); err != nil {
		return refuseUseUnrecorded
	}

	return nil
}
