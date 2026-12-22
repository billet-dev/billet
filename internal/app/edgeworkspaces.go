package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/edge"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// edgeWorkspaces is the API's workspaces over the ledger and the workspace
// controller's request side (#517): a person's own workspaces, created, forked and
// resumed only once the repository's workspaces App proves them able to write, and
// every refusal worded here in billet's words, never GitHub's.
type edgeWorkspaces struct {
	a *alloc.Allocator
	// homeTarget finds where an owner's home is to be removed from, for their own request to remove it
	// (#1465); nil where the deployment keeps no homes.
	homeTarget homeTargetOf
	// push is web push's service (#519), nil where it is off, whose notifier serveEdge runs once the
	// agent reader it reads through exists.
	push *pushService
	req  *workspacectl.Requests
	// checkout reads what a workspace's checkout holds; nil is could-not-tell.
	checkout func(ctx context.Context, ws workspace.Workspace) (api.Checkout, error)
	// proofs is GitHub's recent word on the people workspaces are shared with (#1322),
	// read on now's clock.
	proofs grantProofs
	now    func() time.Time
	// agent reads what a running workspace's coding agent is doing, as its guest reports it
	// (#1324); nil is a control plane that serves no node wire to ask through.
	agent func(ctx context.Context, ws workspace.Workspace) api.AgentState
	// agentStart asks a running workspace's guest for its owner's start of its agent (#1462),
	// its owner already proved, on the new conversation conversation names where it names one
	// (#1526); nil is a control plane that serves no node wire.
	agentStart func(ctx context.Context, ws workspace.Workspace, restart bool, conversation string) (string, error)
	// log says what a person's act left that the person is not told: a new conversation whose
	// put-back failed (#1526). nil is slog's default.
	log *slog.Logger
	// fresh is each workspace's one new conversation under way (#1526), by its id, under freshMu.
	freshMu sync.Mutex
	fresh   map[string]bool
	// setup reads what became of a running workspace's repository's setup, as its guest
	// reports it (#1588); nil is a control plane that serves no node wire to ask through.
	setup func(ctx context.Context, ws workspace.Workspace) api.SetupState
	// stack reads what became of a running workspace's application's stack, as its guest
	// reports it (#518); nil is a control plane that serves no node wire to ask through.
	stack func(ctx context.Context, ws workspace.Workspace) api.StackState
	// agentTask asks a running workspace's guest for its owner's task for its agent (#1623), its
	// owner already proved; nil is a control plane that serves no node wire.
	agentTask func(ctx context.Context, ws workspace.Workspace, task api.Task) (string, error)
	// terminal is the edge's attach, whose decision a terminal's preflight asks: set once the edge's
	// attach is built and before anything is served.
	terminal *edgeAttach
}

var (
	_ api.AgentStateReader   = (*edgeWorkspaces)(nil)
	_ api.ProofKeeper        = (*edgeWorkspaces)(nil)
	_ api.WorkspaceTerminals = (*edgeWorkspaces)(nil)
)

// refuseTerminalUnbuilt answers a preflight asked of an edge whose attach was never built.
var refuseTerminalUnbuilt = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
	Message: "this deployment offers no terminal in a workspace"}

// Check is a workspace terminal's preflight: the edge's attach's own decision before it opens a
// stream.
func (e *edgeWorkspaces) Check(ctx context.Context, g *webauth.Grant, id string) *api.Refusal {
	if e.terminal == nil {
		return refuseTerminalUnbuilt
	}

	return e.terminal.Check(ctx, g, id)
}

// AgentState is what ws's coding agent is doing, as its guest reports it, or why that is
// unknown: never an error, so a show is never held by a guest.
func (e *edgeWorkspaces) AgentState(ctx context.Context, ws workspace.Workspace) api.AgentState {
	if e.agent == nil {
		return unknownAgent(apiwire.AgentWhyNotOffered)
	}

	return e.agent(ctx, ws)
}

// errCheckoutUnread is every checkout a control plane that serves no node wire is
// asked about: nothing carries the question to a guest, so a removal without discard is
// refused as could-not-tell.
var errCheckoutUnread = &api.CheckoutUnread{Why: "this control plane serves no node wire to ask a workspace's " +
	"guest through"}

// newEdgeWorkspaces is the edge's workspaces: its own request side, built before
// scheduling as the edge is, and given what proves an owner may write wherever a
// target has a workspaces App, then whatever steers a harness's controller.
func newEdgeWorkspaces(cfg *config.Config, a *alloc.Allocator, deployment string, steering []workspacectl.Option,
) (*edgeWorkspaces, error) {
	var block *config.WorkspacesConfig
	if cfg.Server != nil {
		block = cfg.Server.Workspaces
	}

	// WHAT THIS DEPLOYMENT ACCEPTS BOUNDS WHAT A GOLDEN'S AGENTS ADD (#1446).
	opts := []workspacectl.Option{workspacectl.WithAcceptedComponents(cfg.Images.Accepted())}
	if anyWorkspacesApp(cfg) {
		opts = append(opts, workspacectl.WithWriteAccess(NewWorkspaceAccess(cfg)))
	}

	req, err := workspacectl.NewRequests(a, block, append(opts, steering...)...)
	if err != nil {
		return nil, err
	}

	// NO RESOLVER WHERE THE DEPLOYMENT KEEPS NO HOMES, which the edge answers as not offered.
	var homeTarget homeTargetOf

	if cfg.HomesBackend() != "" {
		if homeTarget, err = ownerHomeTarget(cfg, deployment); err != nil {
			return nil, err
		}
	}

	return &edgeWorkspaces{a: a, req: req, now: time.Now, homeTarget: homeTarget}, nil
}

var _ api.Workspaces = (*edgeWorkspaces)(nil)

func (e *edgeWorkspaces) OfOwner(ctx context.Context, ownerID int64, ended bool, limit int,
) ([]workspace.Workspace, error) {
	return e.a.WorkspacesOfOwner(ctx, ownerID, ended, limit)
}

func (e *edgeWorkspaces) Get(ctx context.Context, id string) (workspace.Workspace, error) {
	ws, err := e.a.Workspace(ctx, id)
	if errors.Is(err, alloc.ErrWorkspaceNotFound) {
		return workspace.Workspace{}, api.ErrNoWorkspace
	}

	return ws, err
}

func (e *edgeWorkspaces) Create(ctx context.Context, owner api.WorkspaceOwner, repository, name, golden, ref,
	host, size, resume string, acceptUnsettled bool, task *alloc.Task,
) (workspace.Workspace, error) {
	if !e.req.Configured() {
		return workspace.Workspace{}, workspaceRefusal(workspacectl.ErrNotConfigured, repository)
	}

	// A RESUMED CONVERSATION MAY NAME NO REPOSITORY: the controller reads its own
	// workspace's (#1037).
	organisation, _, ok := config.SplitRepository(repository)
	if !ok && (resume == "" || repository != "") {
		return workspace.Workspace{}, &api.Refusal{Status: http.StatusBadRequest, Code: api.CodeBadRequest,
			Message: "repository is owner/name"}
	}

	ws, err := e.req.Create(ctx, workspacectl.CreateRequest{Owner: owner.Login, Organisation: organisation,
		Repository: repository, Name: name, GoldenID: golden, By: owner.Login, OwnerID: owner.ID, Ref: ref,
		Host: host, Size: size, Resume: resume, AcceptUnsettled: acceptUnsettled, Task: task})

	named := repository
	if named == "" {
		named = "the conversation's repository"
	}

	return ws, workspaceRefusal(err, named)
}

func (e *edgeWorkspaces) Fork(ctx context.Context, owner api.WorkspaceOwner, sourceID, name, branch string,
) (workspace.Workspace, error) {
	source, err := e.Get(ctx, sourceID)
	if err != nil {
		return workspace.Workspace{}, err
	}

	ws, err := e.req.Fork(ctx, sourceID, name, branch, owner.Login)

	return ws, workspaceRefusal(err, source.Repository)
}

func (e *edgeWorkspaces) Resume(ctx context.Context, id, by string) error {
	ws, err := e.Get(ctx, id)
	if err != nil {
		return err
	}

	return workspaceRefusal(e.req.Resume(ctx, id, by), ws.Repository)
}

func (e *edgeWorkspaces) Recover(ctx context.Context, id, by string) error {
	ws, err := e.Get(ctx, id)
	if err != nil {
		return err
	}

	return workspaceRefusal(e.req.Recover(ctx, id, by), ws.Repository)
}

func (e *edgeWorkspaces) Checkout(ctx context.Context, ws workspace.Workspace) (api.Checkout, error) {
	if e.checkout == nil {
		return api.Checkout{}, errCheckoutUnread
	}

	return e.checkout(ctx, ws)
}

// SetCheckoutBranch records the branch a workspace's guest said its checkout is on: its
// claim, which the checkout's reader held to the ref grammar (#1037).
func (e *edgeWorkspaces) SetCheckoutBranch(ctx context.Context, id, branch string) error {
	return e.a.SetCheckoutBranch(ctx, id, branch)
}

func (e *edgeWorkspaces) Suspend(ctx context.Context, id, by string, endHolders bool) error {
	return workspaceRefusal(e.req.Suspend(ctx, id, by, endHolders), "")
}

func (e *edgeWorkspaces) Remove(ctx context.Context, id, by string, guarded bool) error {
	return workspaceRefusal(e.req.Remove(ctx, id, by, guarded), "")
}

// workspaceRefusal is a request's error as the person is told it. A refusal of
// GitHub's is said in billet's words and names the repository the person asked
// about; GitHub not answering is could-not-tell; a refusal of the ledger's is its
// own words, which name only what the request did; and anything else stays an
// error the API answers as could-not-tell.
func workspaceRefusal(err error, repository string) error {
	refuse := func(status int, code apiwire.ErrorCode, words string) error {
		return &api.Refusal{Status: status, Code: code, Message: words}
	}

	switch {
	case err == nil:
		return nil
	case errors.Is(err, workspacectl.ErrNotConfigured):
		return refuse(http.StatusNotImplemented, api.CodeNotOffered,
			"this control plane runs no workspaces (server.workspaces is not configured)")
	case errors.Is(err, workspacectl.ErrNoWriteProof):
		return refuse(http.StatusNotImplemented, api.CodeNotOffered,
			"this control plane cannot prove who may write to a repository: no target has a workspaces App")
	case errors.Is(err, workspacectl.ErrNotTheOwner):
		return refuse(http.StatusForbidden, api.CodeForbidden,
			"GitHub resolves the login you signed in as to another user; sign in again")
	case errors.Is(err, workspacectl.ErrNotProved) && errors.Is(err, github.ErrNoWriteAccess):
		return refuse(http.StatusForbidden, api.CodeForbidden,
			"GitHub does not say you may write to "+repository)
	case errors.Is(err, workspacectl.ErrNotProved) && (errors.Is(err, github.ErrNotCovered) ||
		errors.Is(err, github.ErrOutsideTarget) || errors.Is(err, ErrNoWorkspacesApp)):
		return refuse(http.StatusForbidden, api.CodeForbidden,
			"no workspaces App of this deployment reaches "+repository)
	case errors.Is(err, workspacectl.ErrNotProved):
		return refuse(http.StatusServiceUnavailable, api.CodeUnavailable,
			"GitHub could not be asked whether you may write to "+repository+"; try again")
	case errors.Is(err, alloc.ErrNoGoldenOfSize):
		// A SIZE ASKED FOR is said in the ledger's words, which name the repository's sizes: the
		// repository's own declaration, which a writer of it reads anyway (#519).
		return refuse(http.StatusConflict, api.CodeConflict, sizeWords(err))
	case errors.Is(err, workspacectl.ErrNoGolden):
		return refuse(http.StatusConflict, api.CodeConflict, "no published golden of "+repository+" is the one asked "+
			"for, and no base golden is published for a repository without one; an operator builds either with "+
			"`billet workspaces goldens build` (--base for the deployment's base), and you may ask for its golden "+
			"with `billet ws golden request "+repository+"`")
	case errors.Is(err, alloc.ErrWorkspaceNotFound):
		return api.ErrNoWorkspace
	case errors.Is(err, alloc.ErrGoldenNotFound):
		return refuse(http.StatusConflict, api.CodeConflict, "no such golden")
	case errors.Is(err, alloc.ErrGoldenStale):
		// A GOLDEN NO HOST CAN RESTORE ANY MORE is said apart: waiting makes no room, a rebuild
		// does (#1678).
		return refuse(http.StatusConflict, api.CodeConflict,
			"the golden this workspace is made from was built under another Firecracker, host kernel, guest kernel "+
				"or CPU than every host with room for it has now; an operator rebuilds it with "+
				"`billet workspaces goldens build`")
	case errors.Is(err, alloc.ErrNodeTooOld):
		// ROOM ONLY ON HOSTS TOO OLD for what this workspace asks (a task) is said apart:
		// waiting makes no room, an upgrade does (#519, #1321).
		return refuse(http.StatusConflict, api.CodeConflict,
			"the hosts with room for this workspace run a billet too old for what it asks; an operator upgrades "+
				"them (a task needs node wire 94), or create it without a task")
	case errors.Is(err, alloc.ErrNoCapacity):
		return refuse(http.StatusConflict, api.CodeConflict,
			"no host that runs workspaces has room for this one now; try again later")
	case errors.Is(err, alloc.ErrHostRefused):
		return hostRefusal(err)
	case errors.Is(err, alloc.ErrRemovalUnread):
		// COULD-NOT-TELL, as a read that failed is: the workspace stopped running after its
		// checkout was read and before its removal was recorded (#1039).
		return refuse(http.StatusServiceUnavailable, api.CodeUnavailable, "the workspace is not running now, so "+
			"what its checkout holds cannot be read, and it was not removed: remove it with discard to lose whatever "+
			"it holds, or resume it and ask again")
	case errors.Is(err, alloc.ErrStorageCap):
		// NEVER THE LEDGER'S WORDS (#516): they name other owners' workspaces, nodes and what the whole
		// deployment is charged, which a person is not shown; the operator's `billet check` says which.
		return refuse(http.StatusConflict, api.CodeConflict,
			"the storage this deployment allows its workspaces, or one owner's, would be passed, or what it holds "+
				"cannot be told now; an operator's `billet check` says which")
	case errors.Is(err, alloc.ErrWorkspaceRefused):
		return refuse(http.StatusConflict, api.CodeConflict, ledgerWords(err))
	}

	return err
}

// HostChoicesOffered says this control plane runs workspaces.
func (e *edgeWorkspaces) HostChoicesOffered() bool { return e.req.Configured() }

// HostChoices is the hosts a create of repository naming golden (empty for the one it would start
// from) may name (#519): the golden chosen and the hosts judged by the allocator in one snapshot, as
// a create naming each would be. A repository with no golden a create could start from is
// api.ErrNoGoldenToChoose.
func (e *edgeWorkspaces) HostChoices(ctx context.Context, _ api.WorkspaceOwner, repository, golden, size string,
	task bool,
) (alloc.HostChoiceSet, error) {
	choices, err := e.a.HostChoices(ctx, alloc.ChoiceRequest{Repository: repository, Golden: golden, Size: size,
		BaseImage: e.req.BaseImage(), Task: task})
	if errors.Is(err, alloc.ErrNoChoiceGolden) {
		return alloc.HostChoiceSet{}, api.ErrNoGoldenToChoose
	}

	return choices, err
}

// hostRefusal is a create refused on the host it asked for, by its closed reason (#519), in billet's
// own words, which never name the host, its wire or its room.
func hostRefusal(err error) *api.Refusal {
	refused, _ := errors.AsType[*alloc.HostRefusedError](err)

	switch {
	case refused != nil && refused.Reason == alloc.HostFull:
		return &api.Refusal{Status: http.StatusConflict, Code: apiwire.CodeHostFull,
			Message: "the host asked for has no room for this workspace now; choose another, or try again later"}
	case refused != nil && refused.Reason == alloc.HostNoGolden:
		return &api.Refusal{Status: http.StatusConflict, Code: apiwire.CodeHostNoGolden,
			Message: "the host asked for cannot restore this workspace's golden; choose another"}
	default:
		return &api.Refusal{Status: http.StatusConflict, Code: apiwire.CodeHostUnavailable,
			Message: "the host asked for cannot take a workspace now; choose another"}
	}
}

// ledgerWords is a ledger refusal's own words, without the package's prefix.
// sizeWords is a refusal of a size asked for, in the words after its sentinel.
func sizeWords(err error) string {
	if _, after, ok := strings.Cut(err.Error(), alloc.ErrNoGoldenOfSize.Error()+": "); ok {
		return after
	}

	return "no golden of the size asked for is published"
}

func ledgerWords(err error) string {
	words := strings.TrimPrefix(err.Error(), alloc.ErrWorkspaceRefused.Error()+": ")

	return strings.TrimPrefix(words, "workspace: ")
}

// edgeTokens is the edge's token store over the ledger.
type edgeTokens struct{ a *alloc.Allocator }

var _ edge.TokenStore = edgeTokens{}

func (s edgeTokens) Create(ctx context.Context, t edge.NewToken, maxStanding int64) error {
	err := s.a.CreateEdgeToken(ctx, alloc.NewEdgeToken{ID: t.ID, AccessHash: t.AccessHash,
		AccessExpiresAt: t.AccessExpiresAt, RefreshHash: t.RefreshHash, ClientID: t.ClientID,
		ClientName: t.ClientName, RedirectOrigin: t.RedirectOrigin, GrantType: t.GrantType, Resource: t.Resource,
		Scope: t.Scope, Subject: t.Subject, SubjectID: t.SubjectID, DisplayName: t.DisplayName,
		CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt, ApprovedBy: t.ApprovedBy}, maxStanding)
	switch {
	case errors.Is(err, alloc.ErrTooManyEdgeTokens):
		return fmt.Errorf("%w: %w", edge.ErrTooManyTokens, err)
	case errors.Is(err, alloc.ErrEdgeTokenApprovalEnded):
		return fmt.Errorf("%w: %w", edge.ErrApprovalEnded, err)
	}

	return err
}

func tokenFrom(t *alloc.EdgeToken) edge.Token {
	return edge.Token{ID: t.ID, AccessExpiresAt: t.AccessExpiresAt, ClientID: t.ClientID, ClientName: t.ClientName,
		RedirectOrigin: t.RedirectOrigin, GrantType: t.GrantType, Resource: t.Resource, Scope: t.Scope,
		Subject: t.Subject, SubjectID: t.SubjectID, DisplayName: t.DisplayName, CreatedAt: t.CreatedAt,
		ExpiresAt: t.ExpiresAt, EndedAt: t.EndedAt}
}

func noToken(err error) error {
	if errors.Is(err, alloc.ErrEdgeTokenNotFound) {
		return edge.ErrNoToken
	}

	return err
}

func (s edgeTokens) ByAccess(ctx context.Context, accessHash string) (edge.Token, error) {
	t, err := s.a.EdgeTokenByAccess(ctx, accessHash)
	if err != nil {
		return edge.Token{}, noToken(err)
	}

	return tokenFrom(&t), nil
}

func (s edgeTokens) ByRefresh(ctx context.Context, refreshHash string) (edge.Token, bool, error) {
	t, current, err := s.a.EdgeTokenByRefresh(ctx, refreshHash)
	if err != nil {
		return edge.Token{}, false, noToken(err)
	}

	return tokenFrom(&t), current, nil
}

// ByIDs reads the grants of ids in the ledger's batches (#1114).
func (s edgeTokens) ByIDs(ctx context.Context, ids []string) ([]edge.Token, error) {
	read, err := readInBatches(ctx, ids, s.a.EdgeTokensByID)
	if err != nil {
		return nil, err
	}

	out := make([]edge.Token, 0, len(read))
	for i := range read {
		out = append(out, tokenFrom(&read[i]))
	}

	return out, nil
}

// readInBatches reads ids through read, alloc.EdgeReadBatch at a time, one call a
// batch (#1114): the one way the edge's adapters read rows by id.
func readInBatches[T any](ctx context.Context, ids []string, read func(context.Context, []string) ([]T, error),
) ([]T, error) {
	var out []T
	for start := 0; start < len(ids); start += alloc.EdgeReadBatch {
		got, err := read(ctx, ids[start:min(start+alloc.EdgeReadBatch, len(ids))])
		if err != nil {
			return nil, err
		}
		out = append(out, got...)
	}

	return out, nil
}

func (s edgeTokens) Rotate(ctx context.Context, id, presentedHash string, r edge.Rotation, now time.Time,
) (bool, error) {
	rotated, err := s.a.RotateEdgeToken(ctx, id, presentedHash, alloc.Rotation(r), now)
	if errors.Is(err, alloc.ErrEdgeTokenRotationsSpent) {
		return false, fmt.Errorf("%w: %w", edge.ErrRotationsSpent, err)
	}

	return rotated, err
}

func (s edgeTokens) End(ctx context.Context, id, why, by string) (bool, error) {
	return s.a.EndEdgeToken(ctx, id, alloc.EdgeTokenEnd(why), by)
}

func (s edgeTokens) EndOfPerson(ctx context.Context, subjectID string, madeBy time.Time, why, by string,
) (int64, error) {
	return s.a.EndEdgeTokensOfID(ctx, subjectID, madeBy, alloc.EdgeTokenEnd(why), by)
}

func (s edgeTokens) EndedSince(ctx context.Context, since time.Time, afterID string, limit int,
) ([]edge.EndedSession, error) {
	rows, err := s.a.EdgeTokensEndedSince(ctx, since, afterID, limit)
	if err != nil {
		return nil, err
	}

	out := make([]edge.EndedSession, 0, len(rows))
	for _, r := range rows {
		out = append(out, edge.EndedSession{ID: r.ID, EndedAt: r.EndedAt})
	}

	return out, nil
}
