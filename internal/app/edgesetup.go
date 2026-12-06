package app

import (
	"context"
	"errors"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/guestsetup"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// setupBound bounds one read of a workspace's setup: the relay's open, the node's ask and the
// guest's one line, as an agent's state's read is bounded.
const setupBound = 2 * time.Second

// setupReader asks a running workspace's guest, over its node's relay channel, what became
// of its repository's setup (#1588). It is read only when one workspace is shown, so it keeps
// no answers and limits nothing beyond its bound.
type setupReader struct {
	computes checkoutComputes
	plane    previewStreams
}

func unknownSetup(why string) api.SetupState {
	return api.SetupState{Read: apiwire.SetupUnknown, Why: why, ReportedBy: apiwire.AgentReportedByGuest}
}

// read is ws's setup's state, or why it is unknown: never an error.
func (r *setupReader) read(ctx context.Context, ws workspace.Workspace) api.SetupState {
	ctx, cancel := context.WithTimeout(ctx, setupBound)
	defer cancel()

	cmp, err := r.computes.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil {
		return unknownSetup(apiwire.AgentWhyUnreachable)
	}

	stream, err := r.plane.OpenNodeStream(ctx, cmp.Node, nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceSetup,
		Compute: cmp.ID})
	if err != nil {
		return unknownSetup(agentStreamWhy(err))
	}
	defer stream.Close()

	// THE READ ENDS WITH ITS BOUND, whatever the guest does: the stream is closed under it.
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()

	rec, err := guestsetup.ReadAnswer(stream)

	switch {
	case errors.Is(err, guestsetup.ErrMalformed):
		return unknownSetup(apiwire.AgentWhyUnreadable)
	case err != nil:
		return unknownSetup(apiwire.AgentWhyUnreachable)
	}

	return api.SetupState{Read: apiwire.SetupRead, ReportedBy: apiwire.AgentReportedByGuest,
		State: string(rec.State), Reason: string(rec.Reason), Step: rec.Step, Commit: rec.Commit,
		Seconds: rec.Seconds}
}

var _ api.SetupStateReader = (*edgeWorkspaces)(nil)

// SetupState says whether ws was restored from the deployment's base golden, and, for one
// that runs, what became of its repository's setup, as its guest reports it (#1588). A golden
// that cannot be read is never said to be no base's: its running guest is asked as a base's
// is, and its answer, never asked or otherwise, is what is said.
func (e *edgeWorkspaces) SetupState(ctx context.Context, ws workspace.Workspace) (bool, *api.SetupState) {
	if ws.GoldenID == "" {
		return false, nil
	}

	g, err := e.a.Golden(ctx, ws.GoldenID)
	if err == nil && g.Kind != workspace.GoldenBase {
		return false, nil
	}

	fromBase := err == nil

	if ws.State != workspace.StateRunning || ws.CurrentCompute == "" {
		if !fromBase {
			state := unknownSetup(apiwire.AgentWhyUnreachable)

			return false, &state
		}

		return true, nil
	}

	if e.setup == nil {
		state := unknownSetup(apiwire.AgentWhyNotOffered)

		return fromBase, &state
	}

	state := e.setup(ctx, ws)

	return fromBase, &state
}
