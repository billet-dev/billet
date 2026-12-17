package app

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/gueststack"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// stackBound bounds one read of a workspace's stack: the relay's open, the node's ask and the
// guest's one line, as a setup's.
const stackBound = 2 * time.Second

// stackReader asks a running workspace's guest, over its node's relay channel, what became of
// its application's stack (#518), on the agent's reader's machinery: reads of one compute share
// an answer and those under way are joined, an unreachable answer is kept longer, and at most as
// many computes are asked at once as an agent's reader asks.
type stackReader = guestReader[api.StackState]

// newStackReader is the stack's reader over the ledger's computes and the plane's relay.
func newStackReader(computes checkoutComputes, plane previewStreams) *stackReader {
	return &stackReader{computes: computes, plane: plane, kind: nodeapi.StreamWorkspaceStack, parse: parseStack,
		unknown: unknownStack, why: func(s api.StackState) apiwire.AgentWhy { return s.Why }, wait: stackBound,
		now: time.Now, answered: map[string]guestAnswer[api.StackState]{},
		asking: map[string]*guestAsk[api.StackState]{}}
}

func unknownStack(why apiwire.AgentWhy) api.StackState {
	return api.StackState{Read: apiwire.StackUnknown, Why: why, ReportedBy: apiwire.AgentReportedByGuest}
}

// parseStack reads a guest's answer of what became of its stack.
func parseStack(stream io.Reader) api.StackState {
	rec, err := gueststack.ReadAnswer(stream)

	switch {
	case errors.Is(err, gueststack.ErrMalformed):
		return unknownStack(apiwire.AgentWhyUnreadable)
	case err != nil:
		return unknownStack(apiwire.AgentWhyUnreachable)
	}

	state := api.StackState{Read: apiwire.StackRead, ReportedBy: apiwire.AgentReportedByGuest, State: rec.State,
		Services: rec.Services, Undeclared: rec.Undeclared, Seconds: rec.Seconds, Began: rec.Began}

	if s := rec.Start; s != nil {
		state.Start = &apiwire.StackStart{Result: s.Result, Exit: s.Exit, Stopped: s.Stopped,
			StopUnproved: s.StopUnproved, Running: s.Running, Output: s.Output}
	}

	return state
}

var _ api.StackStateReader = (*edgeWorkspaces)(nil)

// StackState is what became of a running workspace's application's stack, as its guest reports
// it (#518): asked only of a workspace whose golden carries an application, its forks among them
// (a fork carries its source's golden and starts its stack as its source did); nil otherwise, and
// for one that does not run.
func (e *edgeWorkspaces) StackState(ctx context.Context, ws workspace.Workspace) *api.StackState {
	if ws.GoldenID == "" || ws.State != workspace.StateRunning || ws.CurrentCompute == "" {
		return nil
	}

	// A GOLDEN THAT COULD NOT BE READ says nothing of whether there is a stack: its guest is asked,
	// and one with none answers not_started.
	if g, err := e.a.Golden(ctx, ws.GoldenID); err == nil && g.Application == "" {
		return nil
	}

	if e.stack == nil {
		state := unknownStack(apiwire.AgentWhyNotOffered)

		return &state
	}

	state := e.stack(ctx, ws)

	return &state
}
