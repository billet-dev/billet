package app

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/guesthome"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// homeStorageBound bounds one read of a workspace's home's storage, as a stack's.
const homeStorageBound = 2 * time.Second

// homeStorageReader asks a running workspace's guest, over its node's relay channel, whether its
// owner's home answers (#1158), on the agent's reader's machinery.
type homeStorageReader = guestReader[api.HomeStorageState]

// newHomeStorageReader is the home's storage's reader over the ledger's computes and the plane's
// relay.
func newHomeStorageReader(computes checkoutComputes, plane previewStreams) *homeStorageReader {
	return &homeStorageReader{computes: computes, plane: plane, kind: nodeapi.StreamWorkspaceHome,
		parse: parseHomeStorage, unknown: unknownHomeStorage,
		why: func(s api.HomeStorageState) apiwire.AgentWhy { return s.Why }, wait: homeStorageBound,
		now: time.Now, answered: map[string]guestAnswer[api.HomeStorageState]{},
		asking: map[string]*guestAsk[api.HomeStorageState]{}}
}

func unknownHomeStorage(why apiwire.AgentWhy) api.HomeStorageState {
	return api.HomeStorageState{Read: apiwire.HomeStorageUnknown, Why: why, ReportedBy: apiwire.AgentReportedByGuest}
}

// parseHomeStorage reads a guest's answer of its home's storage, with no state for a guest that
// has no CephFS home.
func parseHomeStorage(stream io.Reader) api.HomeStorageState {
	rec, err := guesthome.ReadAnswer(stream)

	switch {
	case errors.Is(err, guesthome.ErrMalformed):
		return unknownHomeStorage(apiwire.AgentWhyUnreadable)
	case err != nil:
		return unknownHomeStorage(apiwire.AgentWhyUnreachable)
	}

	state := api.HomeStorageState{Read: apiwire.HomeStorageRead, ReportedBy: apiwire.AgentReportedByGuest}
	if rec.State != guesthome.StateNone {
		state.State, state.At = apiwire.HomeStorageStatus(rec.State), rec.At
	}

	return state
}

var _ api.HomeStorageReader = (*edgeWorkspaces)(nil)

// HomeStorage is whether a running workspace's owner's home answers, as its guest reports it
// (#1158): nil for one that does not run and one whose guest has no CephFS home.
func (e *edgeWorkspaces) HomeStorage(ctx context.Context, ws workspace.Workspace) *api.HomeStorageState {
	if ws.State != workspace.StateRunning || ws.CurrentCompute == "" {
		return nil
	}

	if e.homeStorage == nil {
		state := unknownHomeStorage(apiwire.AgentWhyNotOffered)

		return &state
	}

	state := e.homeStorage(ctx, ws)
	if state.Read == apiwire.HomeStorageRead && state.State == "" {
		return nil
	}

	return &state
}
