package app

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/guestsetup"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// setupBound bounds one read of a workspace's setup: the relay's open, the node's ask and the
// guest's one line, shorter than an agent's, since a show waits on both.
const setupBound = 2 * time.Second

// setupReader asks a running workspace's guest, over its node's relay channel, what became
// of its repository's setup (#1588), on the agent's reader's machinery: reads of one compute
// share an answer and those under way are joined, an unreachable answer is kept longer, and
// at most as many computes are asked at once as an agent's reader asks, so a show polled
// asks its guest rarely, whatever its guest does with its stream.
type setupReader = guestReader[api.SetupState]

// newSetupReader is the setup's reader over the ledger's computes and the plane's relay.
func newSetupReader(computes checkoutComputes, plane previewStreams) *setupReader {
	return &setupReader{computes: computes, plane: plane, kind: nodeapi.StreamWorkspaceSetup, parse: parseSetup,
		unknown: unknownSetup, why: func(s api.SetupState) apiwire.AgentWhy { return s.Why }, wait: setupBound,
		now: time.Now, answered: map[string]guestAnswer[api.SetupState]{},
		asking: map[string]*guestAsk[api.SetupState]{}}
}

func unknownSetup(why apiwire.AgentWhy) api.SetupState {
	return api.SetupState{Read: apiwire.SetupUnknown, Why: why, ReportedBy: apiwire.AgentReportedByGuest}
}

// parseSetup reads a guest's answer of what became of its setup.
func parseSetup(stream io.Reader) api.SetupState {
	rec, err := guestsetup.ReadAnswer(stream)

	switch {
	case errors.Is(err, guestsetup.ErrMalformed):
		return unknownSetup(apiwire.AgentWhyUnreadable)
	case err != nil:
		return unknownSetup(apiwire.AgentWhyUnreachable)
	}

	return api.SetupState{Read: apiwire.SetupRead, ReportedBy: apiwire.AgentReportedByGuest,
		State: apiwire.SetupStatus(rec.State), Reason: apiwire.SetupReason(rec.Reason), Step: rec.Step, Commit: rec.Commit,
		Seconds: rec.Seconds}
}

var (
	_ api.SetupStateReader  = (*edgeWorkspaces)(nil)
	_ api.NewerGoldenReader = (*edgeWorkspaces)(nil)
)

// NewerGolden is ws's repository's newest golden when ws was not restored from it (#1588),
// from the ledger alone; nil when there is none or it could not be read.
func (e *edgeWorkspaces) NewerGolden(ctx context.Context, ws workspace.Workspace) *api.NewerGolden {
	g, fromBase, err := e.req.NewerGolden(ctx, ws)
	if err != nil || g == nil {
		return nil
	}

	return &api.NewerGolden{ID: g.ID, PublishedAt: g.PublishedAt, Commit: g.ApplicationCommit,
		ReplacesBase: fromBase}
}

// SetupState says whether ws was restored from the deployment's base golden, and, for one
// that runs, what became of its repository's setup, as its guest reports it (#1588). A golden
// that cannot be read is never said to be the base's, and a running workspace's guest is
// asked as a base's is, so its answer, never asked or otherwise, says what the golden could
// not; one that does not run has no setup to say.
func (e *edgeWorkspaces) SetupState(ctx context.Context, ws workspace.Workspace) (bool, *api.SetupState) {
	// A FORK IS ITS SOURCE'S COPY, never a clone of its repository with a setup of its own,
	// whatever golden its source started from: its guest is asked nothing.
	if ws.GoldenID == "" || ws.ForkedFrom != "" {
		return false, nil
	}

	g, err := e.a.Golden(ctx, ws.GoldenID)
	if err == nil && g.Kind != workspace.GoldenBase {
		return false, nil
	}

	fromBase := err == nil

	if ws.State != workspace.StateRunning || ws.CurrentCompute == "" {
		return fromBase, nil
	}

	if e.setup == nil {
		state := unknownSetup(apiwire.AgentWhyNotOffered)

		return fromBase, &state
	}

	state := e.setup(ctx, ws)

	return fromBase, &state
}
