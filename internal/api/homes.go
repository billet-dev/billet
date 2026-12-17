package api

import (
	"context"
	"net/http"
	"strconv"

	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/webauth"
)

// HomeRemoval is a person's removal of their own home in one organisation, as they read it (#1465).
type HomeRemoval = apiwire.HomeRemoval

// HomeRemovalRequestBody asks that the caller's own home in one organisation be removed.
type HomeRemovalRequestBody = apiwire.HomeRemovalRequestBody

// HomeRemovalResponse is the caller's removal of their home in one organisation, or none.
type HomeRemovalResponse = apiwire.HomeRemovalResponse

// HomeRemovalRecord is a removal as a backend reads it.
type HomeRemovalRecord struct {
	ID           string
	State        apiwire.HomeRemovalState
	RequestedAt  string
	AskedByOwner bool
	FinishedAt   string
}

// HomeRemovals is a backend that records a person's request to remove their own home in one
// organisation (#1465), and nothing more: the request is admitted as an operator's removal is,
// refuses their workspace creates there, and waits for an operator's command to carry it out or
// decline it. A person billet gave no home in that organisation is answered as one that does not
// exist.
type HomeRemovals interface {
	RequestHomeRemoval(ctx context.Context, owner WorkspaceOwner, org int64) (HomeRemovalRecord, error)
	HomeRemovalOf(ctx context.Context, owner WorkspaceOwner, org int64) (HomeRemovalRecord, bool, error)
}

var (
	refuseNoHomeRemovals = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane takes no requests to remove a home"}
)

// homeRemovals is the backend's removal side, the caller and the organisation the path names, or why
// there is none.
func (o *WorkspaceOps) homeRemovals(g *webauth.Grant, orgPath string) (HomeRemovals, WorkspaceOwner, int64,
	*Refusal,
) {
	owner, refused := o.owner(g)
	if refused != nil {
		return nil, WorkspaceOwner{}, 0, refused
	}

	hr, ok := o.ws.(HomeRemovals)
	if !ok {
		return nil, WorkspaceOwner{}, 0, refuseNoHomeRemovals
	}

	// AN ORGANISATION BY ITS GITHUB ID, WRITTEN AS ONE: anything else is no organisation at all.
	org, err := strconv.ParseInt(orgPath, 10, 64)
	if err != nil || org <= 0 || strconv.FormatInt(org, 10) != orgPath {
		return nil, WorkspaceOwner{}, 0, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"the organisation is named by its GitHub id"}
	}

	return hr, owner, org, nil
}

// RequestHomeRemoval asks that the caller's own home in the organisation orgPath names be removed,
// only where body confirms that organisation by its id: recorded for an operator to carry out or
// decline, or the removal open already answered as it is.
func (o *WorkspaceOps) RequestHomeRemoval(ctx context.Context, g *webauth.Grant, orgPath string,
	body HomeRemovalRequestBody,
) (HomeRemovalResponse, *Refusal) {
	hr, owner, org, refused := o.homeRemovals(g, orgPath)
	if refused != nil {
		return HomeRemovalResponse{}, refused
	}

	// A REQUEST REPLAYED OR MADE BY MISTAKE OPENS NOTHING: it names the organisation twice.
	if body.Confirm != orgPath {
		return HomeRemovalResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"confirm names the organisation's id, as the path does"}
	}

	r, err := hr.RequestHomeRemoval(ctx, owner, org)
	if err != nil {
		return HomeRemovalResponse{}, asRefusal(err)
	}

	removal := homeRemovalOf(org, &r)

	return HomeRemovalResponse{Removal: &removal}, nil
}

// HomeRemoval is the caller's own removal of their home in the organisation orgPath names: the one
// open, else the newest, or none.
func (o *WorkspaceOps) HomeRemoval(ctx context.Context, g *webauth.Grant, orgPath string,
) (HomeRemovalResponse, *Refusal) {
	hr, owner, org, refused := o.homeRemovals(g, orgPath)
	if refused != nil {
		return HomeRemovalResponse{}, refused
	}

	r, found, err := hr.HomeRemovalOf(ctx, owner, org)

	switch {
	case err != nil:
		return HomeRemovalResponse{}, asRefusal(err)
	case !found:
		return HomeRemovalResponse{}, nil
	}

	removal := homeRemovalOf(org, &r)

	return HomeRemovalResponse{Removal: &removal}, nil
}

// homeRemovalOf is r as its owner reads it, with billet's words for where it stands.
func homeRemovalOf(org int64, r *HomeRemovalRecord) HomeRemoval {
	out := HomeRemoval{ID: r.ID, Organisation: org, State: r.State, RequestedAt: r.RequestedAt,
		AskedByOwner: r.AskedByOwner, FinishedAt: r.FinishedAt}

	switch r.State {
	case apiwire.HomeRemovalOpen:
		out.Message = "Your home's removal is recorded and held for an operator, who carries it out or declines " +
			"it. Until then, no workspace of yours can be created in this organisation."
	case apiwire.HomeRemovalRemoved:
		out.Message = "Your home was removed."
	case apiwire.HomeRemovalAbandoned:
		out.Message = "An operator declined or gave up your home's removal; your home may remain."
	}

	return out
}

func (a *API) requestHomeRemoval(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	var body HomeRemovalRequestBody
	if refused := readBody(r, &body); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	got, refused := a.workspaces.RequestHomeRemoval(r.Context(), g, r.PathValue("org"), body)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	// ACCEPTED, NOT DONE: an operator carries it out.
	WriteJSON(w, http.StatusAccepted, got)
}

func (a *API) getHomeRemoval(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	got, refused := a.workspaces.HomeRemoval(r.Context(), g, r.PathValue("org"))
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, got)
}
