package app

import (
	"context"
	"errors"
	"net/http"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

var (
	_ api.GoldenRequests                = (*edgeWorkspaces)(nil)
	_ api.RepositoryGoldenRequestReader = (*edgeWorkspaces)(nil)
	_ api.GoldenBuildOutputReader       = (*edgeWorkspaces)(nil)
)

// RequestGolden records a person's request for a repository's first golden once GitHub proves
// they may write it (#1588), or answers the one pending.
func (e *edgeWorkspaces) RequestGolden(ctx context.Context, owner api.WorkspaceOwner, repository, note string,
) (workspace.GoldenRequest, bool, error) {
	if !e.req.Configured() {
		return workspace.GoldenRequest{}, false, workspaceRefusal(workspacectl.ErrNotConfigured, repository)
	}

	organisation, _, ok := config.SplitRepository(repository)
	if !ok {
		return workspace.GoldenRequest{}, false, &api.Refusal{Status: http.StatusBadRequest,
			Code: api.CodeBadRequest, Message: "repository is owner/name"}
	}

	r, pending, err := e.req.RequestGolden(ctx, workspacectl.GoldenAsk{Owner: owner.Login,
		Organisation: organisation, Repository: repository, Note: note, OwnerID: owner.ID})

	return r, pending, goldenRequestRefusal(err, repository)
}

// GoldenRequestsOf is a person's own requests, newest first.
func (e *edgeWorkspaces) GoldenRequestsOf(ctx context.Context, ownerID int64, limit int,
) ([]workspace.GoldenRequest, error) {
	list, err := e.req.GoldenRequestsOf(ctx, ownerID, limit)

	return list, goldenRequestRefusal(err, "")
}

// GoldenRequestOf is one of a person's own requests; another's is not found.
func (e *edgeWorkspaces) GoldenRequestOf(ctx context.Context, id string, ownerID int64,
) (workspace.GoldenRequest, error) {
	r, err := e.req.GoldenRequestOfRequester(ctx, id, ownerID)

	return r, goldenRequestRefusal(err, "")
}

// GoldenBuildOutput is what a person's own failed request's golden build said, once GitHub
// proves again that they may write its repository.
func (e *edgeWorkspaces) GoldenBuildOutput(ctx context.Context, owner api.WorkspaceOwner, r workspace.GoldenRequest,
) (string, error) {
	return e.req.GoldenBuildOutput(ctx, owner.ID, r)
}

// CancelGoldenRequest withdraws one of a person's own requests not yet decided.
func (e *edgeWorkspaces) CancelGoldenRequest(ctx context.Context, id string, ownerID int64) error {
	return goldenRequestRefusal(e.req.CancelGoldenRequest(ctx, id, ownerID), "")
}

// RepositoryGoldenRequest is, for a workspace's show, its repository's open or newest request for
// a first golden, or that one may be asked, from the ledger alone; nil when that could not be
// read. Never who asked.
func (e *edgeWorkspaces) RepositoryGoldenRequest(ctx context.Context, ws workspace.Workspace,
) *api.RepositoryGoldenRequest {
	if ws.RepositoryID <= 0 || !e.req.Configured() {
		return nil
	}

	r, found, err := e.req.GoldenRequestOf(ctx, ws.RepositoryID)

	switch {
	case err != nil:
		return nil
	case !found:
		return &api.RepositoryGoldenRequest{Requestable: true}
	}

	// ASKED AGAIN after one that did not build, or after one whose golden is no longer the
	// repository's own (retired since, or the repository renamed): as the ledger would take it.
	requestable := r.State == workspace.GoldenRequestRefused || r.State == workspace.GoldenRequestFailed ||
		r.State == workspace.GoldenRequestCancelled

	if r.State == workspace.GoldenRequestBuilt {
		has, err := e.a.HasOwnGolden(ctx, ws.RepositoryID, ws.Repository)
		if err != nil {
			return nil
		}

		requestable = !has
	}

	return &api.RepositoryGoldenRequest{ID: r.ID, State: apiwire.GoldenRequestState(r.State), RequestedAt: r.RequestedAt,
		Requestable: requestable}
}

// goldenRequestRefusal is a request's error as the API answers it: the ledger's own refusals in
// their words, and a workspace's otherwise.
func goldenRequestRefusal(err error, repository string) error {
	refuse := func(status int, code apiwire.ErrorCode, words string) error {
		return &api.Refusal{Status: status, Code: code, Message: words}
	}

	switch {
	case err == nil:
		return nil
	case errors.Is(err, alloc.ErrGoldenRequestNotFound):
		return refuse(http.StatusNotFound, api.CodeNotFound, "no such golden request")
	case errors.Is(err, alloc.ErrHasGolden):
		return refuse(http.StatusConflict, api.CodeConflict, repository+" has a golden of its own; a new "+
			"workspace of it starts from that")
	case errors.Is(err, alloc.ErrGoldenRequestsBounded):
		return refuse(http.StatusTooManyRequests, api.CodeTooManyRequests, "too many golden requests in a day: "+
			"a person asks for at most 10, and a repository is asked for at most 5; try again tomorrow")
	}

	return workspaceRefusal(err, repository)
}
