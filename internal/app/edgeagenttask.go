package app

import (
	"context"
	"net/http"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/workspace"
)

var _ api.AgentTasker = (*edgeWorkspaces)(nil)

// refuseTaskScheduled is a task for a workspace a scheduled run still holds, whose end is decided
// from that agent (#1321).
var refuseTaskScheduled = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
	Message: "a scheduled run still holds this workspace, and decides its end from its agent; give a task once " +
		"the run has ended"}

// refuseTaskRunsUnread is a task whose workspace's scheduled runs could not be read.
var refuseTaskRunsUnread = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
	Message: "whether a scheduled run holds this workspace could not be read; try again"}

// GiveTask asks ws's guest for its owner's task for its agent (#1623), its owner proved already:
// never while a scheduled run of its holds it, nor where that cannot be read.
func (e *edgeWorkspaces) GiveTask(ctx context.Context, ws workspace.Workspace, task api.Task) (string, error) {
	if e.agentTask == nil {
		return "", refuseAgentNoWire
	}

	if err := e.heldBySchedule(ctx, ws); err != nil {
		return "", err
	}

	if err := e.recordUse(ctx, ws); err != nil {
		return "", err
	}

	return e.agentTask(ctx, ws, task)
}

// heldBySchedule refuses ws while a scheduled run of its is open, and where that cannot be
// read.
func (e *edgeWorkspaces) heldBySchedule(ctx context.Context, ws workspace.Workspace) error {
	return e.heldByScheduleSaying(ctx, ws, refuseTaskScheduled)
}

// heldByScheduleSaying is heldBySchedule, refusing a workspace a run holds as held says.
func (e *edgeWorkspaces) heldByScheduleSaying(ctx context.Context, ws workspace.Workspace, held *api.Refusal) error {
	runs, err := e.a.OpenScheduleRuns(ctx)
	if err != nil {
		return refuseTaskRunsUnread
	}

	for i := range runs {
		if runs[i].WorkspaceID == ws.ID {
			return held
		}
	}

	return nil
}
