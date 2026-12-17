package app

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

var _ api.HomeRemovals = (*edgeWorkspaces)(nil)

// A PERSON'S REQUEST TO REMOVE THEIR OWN HOME (#1465) records their intent and nothing more: it is
// admitted as an operator's removal is (alloc.BeginHomeRemovalAs, which refuses it while they have a
// workspace not destroyed or a home key still owed, binds an EFS removal to their own access point by
// id, and records the request in the removal's trail with their GitHub user id), holds their workspace
// starts in that organisation, and waits for an operator's `billet workspaces homes remove` to carry it
// out or `abandon` to decline it. Nothing here, nor anything the control plane runs, carries it out.

// homeTargetOf is where an owner's home is to be removed from: its backend, the place a removal is
// admitted at, and, for EFS, the owner's own access point by id, "" where the file system holds none.
type homeTargetOf func(ctx context.Context, owner agentauth.Owner) (backend, place, target string, err error)

// ownerHomeTarget is homeTargetOf for cfg's homes, built for each request as the operator's command
// builds them, or nil where the deployment keeps no homes.
func ownerHomeTarget(cfg *config.Config, a *alloc.Allocator) homeTargetOf {
	switch cfg.HomesBackend() {
	case config.HomesEFS:
		return func(ctx context.Context, owner agentauth.Owner) (string, string, string, error) {
			deployment, err := state.DeploymentID(cfg.Server.IdentityDir)
			if err != nil {
				return "", "", "", err
			}

			homes, err := NewEFSHomes(*cfg.Server.Workspaces.Homes.EFS, deployment, a)
			if err != nil {
				return "", "", "", err
			}

			target, err := homes.RemovalTarget(ctx, owner)

			return config.HomesEFS, homes.Where(), target, err
		}
	case config.HomesCephFS:
		return func(ctx context.Context, _ agentauth.Owner) (string, string, string, error) {
			deployment, err := state.DeploymentID(cfg.Server.IdentityDir)
			if err != nil {
				return "", "", "", err
			}

			homes, err := NewCephFSHomes(*cfg.Server.Workspaces.Homes.CephFS, deployment)
			if err != nil {
				return "", "", "", err
			}
			defer homes.Close()

			place, err := homes.Where(ctx)

			return config.HomesCephFS, place, "", err
		}
	default:
		return nil
	}
}

var (
	refuseNoHomes = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "this deployment keeps no homes"}
	refuseNoHomeHere = &api.Refusal{Status: http.StatusNotFound, Code: api.CodeNotFound,
		Message: "no home of yours in that organisation"}
	refuseHomeUnfound = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "your home could not be found as one billet can remove; an operator can see to it"}
)

// RequestHomeRemoval records owner's request to remove their own home in organisation org, or answers
// the removal of it open already.
func (e *edgeWorkspaces) RequestHomeRemoval(ctx context.Context, owner api.WorkspaceOwner, org int64,
) (api.HomeRemovalRecord, error) {
	if e.homeTarget == nil {
		return api.HomeRemovalRecord{}, refuseNoHomes
	}

	if refused := e.homeOf(ctx, owner, org); refused != nil {
		return api.HomeRemovalRecord{}, refused
	}

	// THE ONE OPEN IS ANSWERED AS IT IS, never another admitted beside it, and its access point never
	// found again.
	open, found, err := e.a.OpenHomeRemoval(ctx, org, owner.ID)

	switch {
	case err != nil:
		return api.HomeRemovalRecord{}, err
	case found:
		return homeRemovalRecordOf(&open), nil
	}

	backend, place, target, err := e.homeTarget(ctx, agentauth.Owner{Org: org, User: owner.ID})
	if err != nil {
		e.logger().Warn("an owner's home could not be found for its removal", "org", org, "user", owner.ID,
			"error", err)

		return api.HomeRemovalRecord{}, refuseHomeUnfound
	}

	r, err := e.a.BeginHomeRemovalAs(ctx, org, owner.ID, backend, place, target, alloc.OwnerActor(owner.ID))

	switch {
	case errors.Is(err, alloc.ErrHomeRemovalRefused):
		return api.HomeRemovalRecord{}, &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
			Message: strings.TrimPrefix(err.Error(), alloc.ErrHomeRemovalRefused.Error()+": ")}
	case err != nil:
		return api.HomeRemovalRecord{}, err
	}

	return homeRemovalRecordOf(&r), nil
}

// HomeRemovalOf is owner's removal of their home in organisation org: the one open, else the newest.
func (e *edgeWorkspaces) HomeRemovalOf(ctx context.Context, owner api.WorkspaceOwner, org int64,
) (api.HomeRemovalRecord, bool, error) {
	if e.homeTarget == nil {
		return api.HomeRemovalRecord{}, false, refuseNoHomes
	}

	if refused := e.homeOf(ctx, owner, org); refused != nil {
		return api.HomeRemovalRecord{}, false, refused
	}

	all, err := e.a.HomeRemovals(ctx, org, owner.ID, 100)
	if err != nil {
		return api.HomeRemovalRecord{}, false, err
	}

	for i := range all {
		if all[i].Open {
			return homeRemovalRecordOf(&all[i]), true, nil
		}
	}

	if len(all) == 0 {
		return api.HomeRemovalRecord{}, false, nil
	}

	return homeRemovalRecordOf(&all[0]), true, nil
}

// homeOf is nil where billet gave owner a home in org, and their home's absence, answered as one that does
// not exist, otherwise: a person names only a home billet gave them.
func (e *edgeWorkspaces) homeOf(ctx context.Context, owner api.WorkspaceOwner, org int64) *api.Refusal {
	given, err := e.a.HomeGiven(ctx, org, owner.ID)

	switch {
	case err != nil:
		return &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
			Message: "whether you have a home there could not be read"}
	case !given:
		return refuseNoHomeHere
	}

	return nil
}

// homeRemovalRecordOf is r as the API reads it.
func homeRemovalRecordOf(r *alloc.HomeRemoval) api.HomeRemovalRecord {
	stands := apiwire.HomeRemovalRemoved

	switch {
	case r.Open:
		stands = apiwire.HomeRemovalOpen
	case r.Abandoned:
		stands = apiwire.HomeRemovalAbandoned
	}

	return api.HomeRemovalRecord{ID: r.ID, State: stands, RequestedAt: r.RequestedAt,
		AskedByOwner: r.RequestedBy == alloc.OwnerActor(r.User).String(), FinishedAt: r.FinishedAt}
}
