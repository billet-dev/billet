package api

import (
	"context"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/workspace"
)

// GoldenRequest is a person's request for a repository's first golden, as its requester reads
// it (#1588).
type GoldenRequest = apiwire.GoldenRequest

// GoldenRequestBody asks for a repository's first golden.
type GoldenRequestBody = apiwire.GoldenRequestBody

// GoldenRequestResponse is a request recorded, or the one pending for its repository.
type GoldenRequestResponse = apiwire.GoldenRequestResponse

// GoldenRequestList is a person's requests, newest first.
type GoldenRequestList = apiwire.GoldenRequestList

// RepositoryGoldenRequest is what a workspace's show says of its repository's request.
type RepositoryGoldenRequest = apiwire.RepositoryGoldenRequest

// GoldenRequests is a backend that records a person's requests for a repository's first golden
// (#1588): each proved by GitHub's ids, a second answering the one pending, and every read and
// withdrawal the requester's alone, another's answered as one that does not exist.
type GoldenRequests interface {
	RequestGolden(ctx context.Context, owner WorkspaceOwner, repository, note string) (workspace.GoldenRequest,
		bool, error)
	GoldenRequestsOf(ctx context.Context, ownerID int64, limit int) ([]workspace.GoldenRequest, error)
	GoldenRequestOf(ctx context.Context, id string, ownerID int64) (workspace.GoldenRequest, error)
	CancelGoldenRequest(ctx context.Context, id string, ownerID int64) error
}

// GoldenBuildOutputReader is a backend that says what a person's own failed request's golden
// build said, as its ledger keeps it, once GitHub proves again that they may write its repository:
// nothing for a golden that kept none, and an error, nothing read, for a proof refused or not had.
type GoldenBuildOutputReader interface {
	GoldenBuildOutput(ctx context.Context, owner WorkspaceOwner, r workspace.GoldenRequest) (string, error)
}

// RepositoryGoldenRequestReader is a backend that says, for a workspace restored from the
// deployment's base golden, its repository's request for a first golden, or that one may be
// asked; from the ledger alone, nil when it could not be read.
type RepositoryGoldenRequestReader interface {
	RepositoryGoldenRequest(ctx context.Context, ws workspace.Workspace) *RepositoryGoldenRequest
}

// goldenRequestLimit bounds a person's listing.
const goldenRequestLimit = 100

var refuseNoGoldenRequests = &Refusal{http.StatusNotImplemented, CodeNotOffered,
	"this control plane takes no requests for a golden"}

// goldenRequests is the backend's request side, or why there is none.
func (o *WorkspaceOps) goldenRequests(g *webauth.Grant) (GoldenRequests, WorkspaceOwner, *Refusal) {
	owner, refused := o.owner(g)
	if refused != nil {
		return nil, WorkspaceOwner{}, refused
	}

	gr, ok := o.ws.(GoldenRequests)
	if !ok {
		return nil, WorkspaceOwner{}, refuseNoGoldenRequests
	}

	return gr, owner, nil
}

// RequestGolden asks for a repository's first golden for the caller: recorded once GitHub proves
// they may write it, or the one pending answered, pending.
func (o *WorkspaceOps) RequestGolden(ctx context.Context, g *webauth.Grant, req GoldenRequestBody,
) (GoldenRequestResponse, *Refusal) {
	gr, owner, refused := o.goldenRequests(g)
	if refused != nil {
		return GoldenRequestResponse{}, refused
	}

	if owner, name, ok := strings.Cut(req.Repository, "/"); !ok || owner == "" || name == "" ||
		strings.Contains(name, "/") || len(req.Repository) > 140 {
		return GoldenRequestResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest, "repository is owner/name"}
	}

	if len(req.Note) > workspace.MaxGoldenRequestNote || !utf8.ValidString(req.Note) {
		return GoldenRequestResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"note is at most 512 bytes of UTF-8"}
	}

	r, pending, err := gr.RequestGolden(ctx, owner, req.Repository, req.Note)
	if err != nil {
		return GoldenRequestResponse{}, asRefusal(err)
	}

	answer := goldenRequestOf(&r)

	// ANOTHER PERSON'S OPEN REQUEST IS ANSWERED AS A SHOW SAYS IT: its id, state and when it was
	// asked, never who asked, their words, or how it was decided.
	if pending && r.RequestedByID != owner.ID {
		answer = GoldenRequest{ID: r.ID, Repository: r.Scope, State: apiwire.GoldenRequestState(r.State), RequestedAt: r.RequestedAt}
	}

	return GoldenRequestResponse{GoldenRequest: answer, Pending: pending}, nil
}

// GoldenRequests is the caller's own requests, newest first.
func (o *WorkspaceOps) GoldenRequests(ctx context.Context, g *webauth.Grant) (GoldenRequestList, *Refusal) {
	gr, owner, refused := o.goldenRequests(g)
	if refused != nil {
		return GoldenRequestList{}, refused
	}

	list, err := gr.GoldenRequestsOf(ctx, owner.ID, goldenRequestLimit)
	if err != nil {
		return GoldenRequestList{}, asRefusal(err)
	}

	out := GoldenRequestList{Requests: make([]GoldenRequest, 0, len(list))}
	for i := range list {
		out.Requests = append(out.Requests, goldenRequestOf(&list[i]))
	}

	return out, nil
}

// GoldenRequest is one of the caller's own requests.
func (o *WorkspaceOps) GoldenRequest(ctx context.Context, g *webauth.Grant, id string) (GoldenRequest, *Refusal) {
	gr, owner, refused := o.goldenRequests(g)
	if refused != nil {
		return GoldenRequest{}, refused
	}

	if workspace.CheckID(id) != nil {
		return GoldenRequest{}, refuseNoGoldenRequest
	}

	r, err := gr.GoldenRequestOf(ctx, id, owner.ID)
	if err != nil {
		return GoldenRequest{}, asRefusal(err)
	}

	answer := goldenRequestOf(&r)

	// WHAT ITS FAILED BUILD SAID, for the requester to read why: the build's guest's word, its
	// repository's commit's own, shown only once GitHub says again they may write it; a backend
	// that keeps none, could not read it or could not prove them leaves it out.
	if reader, ok := gr.(GoldenBuildOutputReader); ok && r.State == workspace.GoldenRequestFailed &&
		r.GoldenID != "" {
		output, err := reader.GoldenBuildOutput(ctx, owner, r)
		if err != nil {
			answer.BuildOutputUnread = true
		} else {
			answer.BuildOutput = output
		}
	}

	return answer, nil
}

// CancelGoldenRequest withdraws one of the caller's own requests not yet decided.
func (o *WorkspaceOps) CancelGoldenRequest(ctx context.Context, g *webauth.Grant, id string) (GoldenRequest,
	*Refusal,
) {
	gr, owner, refused := o.goldenRequests(g)
	if refused != nil {
		return GoldenRequest{}, refused
	}

	if workspace.CheckID(id) != nil {
		return GoldenRequest{}, refuseNoGoldenRequest
	}

	if err := gr.CancelGoldenRequest(ctx, id, owner.ID); err != nil {
		return GoldenRequest{}, asRefusal(err)
	}

	r, err := gr.GoldenRequestOf(ctx, id, owner.ID)
	if err != nil {
		return GoldenRequest{}, asRefusal(err)
	}

	return goldenRequestOf(&r), nil
}

// refuseNoGoldenRequest is a request that does not exist, or is another person's.
var refuseNoGoldenRequest = &Refusal{http.StatusNotFound, CodeNotFound, "no such golden request"}

// repositoryRequestOf is ws's repository's request for its show, or nil.
func (o *WorkspaceOps) repositoryRequestOf(ctx context.Context, ws workspace.Workspace) *RepositoryGoldenRequest {
	reader, ok := o.ws.(RepositoryGoldenRequestReader)
	if !ok {
		return nil
	}

	return reader.RepositoryGoldenRequest(ctx, ws)
}

// goldenRequestOf is a request as its requester reads it.
func goldenRequestOf(r *workspace.GoldenRequest) GoldenRequest {
	return GoldenRequest{ID: r.ID, Repository: r.Scope, RequestedBy: r.RequestedBy, Note: r.Note,
		State: apiwire.GoldenRequestState(r.State), RequestedAt: r.RequestedAt, Golden: r.GoldenID, DecidedAt: r.DecidedAt,
		Detail: r.Detail}
}

func (a *API) requestGolden(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	var req GoldenRequestBody
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	got, refused := a.workspaces.RequestGolden(r.Context(), g, req)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	// ONE STATUS FOR BOTH: pending says whether it was recorded now or was open already.
	WriteJSON(w, http.StatusOK, got)
}

func (a *API) listGoldenRequests(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	list, refused := a.workspaces.GoldenRequests(r.Context(), g)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, list)
}

func (a *API) getGoldenRequest(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	got, refused := a.workspaces.GoldenRequest(r.Context(), g, r.PathValue("id"))
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, got)
}

func (a *API) cancelGoldenRequest(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	got, refused := a.workspaces.CancelGoldenRequest(r.Context(), g, r.PathValue("id"))
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, got)
}
