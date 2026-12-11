package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
	"github.com/billet-dev/billet/internal/workspace"
)

// A TASK AN MCP CLIENT ASKED, WAITING FOR ITS WORKSPACE'S OWNER (#1623, migration 130). It is
// recorded with its words and who asked, and moves only from the state it was read in: one open
// a workspace, so its owner confirms the words they read and no other. Nothing here asks an agent
// anything; a confirm either rides the workspace's first launch, written into workspace_tasks in
// one transaction while that launch is unsent, or is delivered to its running guest by the edge.

var (
	// ErrTaskRequestOpen is an ask while the workspace's task already waits or is being delivered.
	ErrTaskRequestOpen = errors.New("alloc: a task already waits for this workspace's owner")
	// ErrTaskRequestMoved is a decision of a request no longer in the state it was read in.
	ErrTaskRequestMoved = errors.New("alloc: the task is no longer the one it was")
	// ErrTaskRequestNotFound is a request this ledger does not hold.
	ErrTaskRequestNotFound = errors.New("alloc: task not found")
	// ErrTaskNotRideable is a confirm the workspace's first launch cannot carry now: its workspace
	// is not creating, its launch was sent or is not on a host at TaskWireVersion, it resumes a
	// conversation, or its create already carries a task.
	ErrTaskNotRideable = errors.New("alloc: the workspace's first launch cannot carry the task now")
)

// TaskAsk is a task an MCP client asks for a workspace's agent.
type TaskAsk struct {
	WorkspaceID, Prompt string
	Mode                schedule.PermissionMode
	// Client is the name the client gave itself, and Token the edge token it asked with.
	Client, Token string
}

// check is the ask held to a schedule's bounds and settable modes (#1321).
func (t TaskAsk) check() error {
	if err := schedule.CheckPrompt(t.Prompt); err != nil {
		return fmt.Errorf("%w: %w", ErrWorkspaceRefused, err)
	}

	// AN ASK IS A CLIENT'S, never its owner's own hand, which alone names bypassPermissions.
	if !t.Mode.Settable() || t.Mode == schedule.PermissionBypass {
		return fmt.Errorf("%w: a task a client asks is in auto or acceptEdits", ErrWorkspaceRefused)
	}

	return nil
}

// RecordTaskRequest records ask, waiting for its workspace's owner: refused for a workspace that
// does not exist or has ended, and while another of its tasks is open.
func (a *Allocator) RecordTaskRequest(ctx context.Context, ask TaskAsk) (workspace.TaskRequest, error) {
	if err := ask.check(); err != nil {
		return workspace.TaskRequest{}, err
	}

	id, err := newLeaseID()
	if err != nil {
		return workspace.TaskRequest{}, err
	}

	var row ledgerdb.WorkspaceTaskRequest

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		ws, err := q.ReadWorkspace(ctx, ask.WorkspaceID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: %s", ErrWorkspaceNotFound, ask.WorkspaceID)
		case err != nil:
			return fmt.Errorf("alloc: read workspace %s: %w", ask.WorkspaceID, err)
		case ended(workspace.State(ws.State)):
			return fmt.Errorf("%w: workspace %s has ended", ErrWorkspaceRefused, ws.Name)
		}

		row, err = recordTaskRequestTx(ctx, q, id, ask, ts(a.now()))

		return err
	})
	if err != nil {
		return workspace.TaskRequest{}, err
	}

	return taskRequestOf(row), nil
}

// recordTaskRequestTx records ask under id at now inside the caller's transaction, refusing it
// while another task of its workspace is open.
func recordTaskRequestTx(ctx context.Context, q state.WriteOps, id string, ask TaskAsk, now string) (
	ledgerdb.WorkspaceTaskRequest, error,
) {
	switch _, err := q.ReadOpenWorkspaceTaskRequest(ctx, ask.WorkspaceID); {
	case err == nil:
		return ledgerdb.WorkspaceTaskRequest{}, ErrTaskRequestOpen
	case !errors.Is(err, sql.ErrNoRows):
		return ledgerdb.WorkspaceTaskRequest{}, fmt.Errorf("alloc: read workspace %s's open task: %w", ask.WorkspaceID,
			err)
	}

	row := ledgerdb.WorkspaceTaskRequest{ID: id, WorkspaceID: ask.WorkspaceID, Prompt: ask.Prompt,
		PermissionMode: string(ask.Mode), AskedByClient: workspace.ClientName(ask.Client), AskedByToken: ask.Token,
		AskedAt: now, State: string(workspace.TaskWaiting)}

	if err := q.InsertWorkspaceTaskRequest(ctx, ledgerdb.InsertWorkspaceTaskRequestParams{ID: row.ID,
		WorkspaceID: row.WorkspaceID, Prompt: row.Prompt, PermissionMode: row.PermissionMode,
		AskedByClient: row.AskedByClient, AskedByToken: row.AskedByToken, AskedAt: row.AskedAt}); err != nil {
		return ledgerdb.WorkspaceTaskRequest{}, fmt.Errorf("alloc: record a task for workspace %s: %w",
			ask.WorkspaceID, err)
	}

	return row, nil
}

// OpenTaskRequest is the workspace's one task waiting or being delivered, false for none.
func (a *Allocator) OpenTaskRequest(ctx context.Context, workspaceID string) (workspace.TaskRequest, bool, error) {
	var (
		row   ledgerdb.WorkspaceTaskRequest
		found bool
	)

	err := a.db.View(ctx, func(q querier) error {
		var err error

		row, err = state.ReadQueries(q).ReadOpenWorkspaceTaskRequest(ctx, workspaceID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("alloc: read workspace %s's open task: %w", workspaceID, err)
		}

		found = true

		return nil
	})
	if err != nil || !found {
		return workspace.TaskRequest{}, false, err
	}

	return taskRequestOf(row), true, nil
}

// TaskRequest is the request id.
func (a *Allocator) TaskRequest(ctx context.Context, id string) (workspace.TaskRequest, error) {
	var row ledgerdb.WorkspaceTaskRequest

	err := a.db.View(ctx, func(q querier) error {
		var err error

		row, err = state.ReadQueries(q).ReadWorkspaceTaskRequest(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: %s", ErrTaskRequestNotFound, id)
		case err != nil:
			return fmt.Errorf("alloc: read task %s: %w", id, err)
		}

		return nil
	})
	if err != nil {
		return workspace.TaskRequest{}, err
	}

	return taskRequestOf(row), nil
}

// TaskDecision is a request's move out of From, decided by By through the grant Client names, its
// own hand or not (#1656): to To, with the start its guest accepted it under and why.
type TaskDecision struct {
	From, To                 workspace.TaskRequestState
	StartRequest, By, Detail string
	Client                   string
	OwnHand                  bool
}

// DecideTaskRequest moves request id as d says, only from d.From: ErrTaskRequestMoved where it is
// no longer there.
func (a *Allocator) DecideTaskRequest(ctx context.Context, id string, d TaskDecision) error {
	if !d.From.Valid() || !d.To.Valid() {
		return fmt.Errorf("alloc: a task's move from %q to %q is outside its states", d.From, d.To)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return decideTaskRequestTx(ctx, state.WriteQueries(tx), id, d, ts(a.now()))
	})
}

func decideTaskRequestTx(ctx context.Context, q state.WriteOps, id string, d TaskDecision, now string) error {
	n, err := q.DecideWorkspaceTaskRequest(ctx, ledgerdb.DecideWorkspaceTaskRequestParams{State: string(d.To),
		StartRequest: d.StartRequest, DecidedAt: now, DecidedBy: d.By, DecidedByClient: d.Client,
		DecidedOwnHand: boolInt(d.OwnHand && d.Client != ""), Detail: d.Detail, ID: id,
		FromState: string(d.From)})

	switch {
	case err != nil:
		return fmt.Errorf("alloc: decide task %s: %w", id, err)
	case n == 0:
		return fmt.Errorf("%w: task %s is no longer %s", ErrTaskRequestMoved, id, d.From)
	}

	return nil
}

// RideTaskRequest confirms waiting request id onto its workspace's first launch, by by through the
// grant client names, its own hand or not (#1656), in one transaction: only while its workspace
// is creating, beginning a conversation of its own and carrying no task already, its compute
// still placed (no launch has claimed it) on a host at TaskWireVersion. The task is written into
// workspace_tasks, which that launch asks (as a create's task, #1631), the compute's epoch moved
// so a dispatch that read no task before this is fenced out and reads it again, and the request
// marked delivered. Anything else is ErrTaskNotRideable, nothing written.
func (a *Allocator) RideTaskRequest(ctx context.Context, id, by, client string, ownHand bool) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		now := ts(a.now())

		req, err := q.ReadWorkspaceTaskRequest(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: %s", ErrTaskRequestNotFound, id)
		case err != nil:
			return fmt.Errorf("alloc: read task %s: %w", id, err)
		case workspace.TaskRequestState(req.State) != workspace.TaskWaiting:
			return fmt.Errorf("%w: task %s is %s", ErrTaskRequestMoved, id, req.State)
		}

		if err := rideableTx(ctx, q, req.WorkspaceID); err != nil {
			return err
		}

		if err := q.InsertWorkspaceTask(ctx, ledgerdb.InsertWorkspaceTaskParams{WorkspaceID: req.WorkspaceID,
			Prompt: req.Prompt, PermissionMode: req.PermissionMode, CreatedAt: now}); err != nil {
			return fmt.Errorf("alloc: record workspace %s's task: %w", req.WorkspaceID, err)
		}

		return decideTaskRequestTx(ctx, q, id, TaskDecision{From: workspace.TaskWaiting, To: workspace.TaskDelivered,
			By: by, Client: client, OwnHand: ownHand, Detail: "carried by the workspace's first launch"}, now)
	})
}

// rideableTx says the creating workspace's first launch may carry a task now, fencing its compute
// so a dispatch that read none before is refused at its claim: ErrTaskNotRideable otherwise.
func rideableTx(ctx context.Context, q state.WriteOps, workspaceID string) error {
	ws, err := q.ReadWorkspace(ctx, workspaceID)
	if err != nil {
		return fmt.Errorf("alloc: read workspace %s: %w", workspaceID, err)
	}

	switch {
	case workspace.State(ws.State) != workspace.StateCreating || ws.CurrentCompute == "":
		return fmt.Errorf("%w: workspace %s is %s", ErrTaskNotRideable, ws.Name, ws.State)
	case ws.ConversationResumed != 0:
		return fmt.Errorf("%w: workspace %s resumes a conversation, which was asked before", ErrTaskNotRideable,
			ws.Name)
	// A FORK'S START IS A FORK, WHICH CARRIES NO TASK (workspacectl's taskOf): its task waits
	// until it runs.
	case ws.ForkedFrom != "":
		return fmt.Errorf("%w: workspace %s is a fork, whose start carries no task", ErrTaskNotRideable, ws.Name)
	// NOR A RECOVERY'S (#1688), which taskOf carries none on either: its task waits until it runs.
	case ws.RecoveredAt != "":
		return fmt.Errorf("%w: workspace %s is being recovered, whose start carries no task", ErrTaskNotRideable,
			ws.Name)
	}

	switch _, err := q.ReadWorkspaceTask(ctx, workspaceID); {
	case err == nil:
		return fmt.Errorf("%w: workspace %s's create carries a task already", ErrTaskNotRideable, ws.Name)
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("alloc: read workspace %s's task: %w", workspaceID, err)
	}

	cmp, err := q.ReadWorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil {
		return fmt.Errorf("alloc: read workspace %s's compute: %w", ws.Name, err)
	}

	if !hostAtWire(ctx, q, cmp.Node, TaskWireVersion) {
		return fmt.Errorf("%w: workspace %s's host is below the wire a task's launch needs", ErrTaskNotRideable,
			ws.Name)
	}

	// THE LAUNCH IS UNSENT ONLY WHILE ITS COMPUTE IS PLACED, and this move of its epoch fences a
	// dispatch that read the launch before.
	switch n, err := q.FenceWorkspaceComputeUnsent(ctx, cmp.ID); {
	case err != nil:
		return fmt.Errorf("alloc: fence workspace %s's launch: %w", ws.Name, err)
	case n == 0:
		return fmt.Errorf("%w: workspace %s's launch was sent", ErrTaskNotRideable, ws.Name)
	}

	return nil
}

// hostAtWire says node is registered at wire or later; a host that cannot be read is not.
func hostAtWire(ctx context.Context, q state.WriteOps, node string, wire int) bool {
	rows, err := q.ListNodeWireVersions(ctx)
	if err != nil {
		return false
	}

	for _, r := range rows {
		if r.Name == node {
			return r.WireVersion >= int64(wire)
		}
	}

	return false
}

func taskRequestOf(r ledgerdb.WorkspaceTaskRequest) workspace.TaskRequest {
	return workspace.TaskRequest{ID: r.ID, WorkspaceID: r.WorkspaceID, Prompt: r.Prompt,
		PermissionMode: r.PermissionMode, AskedByClient: r.AskedByClient, AskedByToken: r.AskedByToken,
		AskedAt: parseStamp(r.AskedAt), State: workspace.TaskRequestState(r.State), StartRequest: r.StartRequest,
		DecidedAt: parseStamp(r.DecidedAt), DecidedBy: r.DecidedBy, DecidedByClient: r.DecidedByClient,
		DecidedOwnHand: r.DecidedByClient != "" && r.DecidedOwnHand == 1, Detail: r.Detail}
}

// ended says a workspace in s ends or has ended, so no task of its may be asked.
func ended(s workspace.State) bool {
	return s == workspace.StateDestroying || s == workspace.StateDestroyed || s == workspace.StateFailed
}
