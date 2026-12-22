package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/store/ceph"
)

var _ api.HomeRemovals = (*edgeWorkspaces)(nil)

// A PERSON'S REQUEST TO REMOVE THEIR OWN HOME (#1465) records their intent and nothing more: it is
// admitted as an operator's removal is (alloc.BeginHomeRemovalAs, which refuses it while they have a
// workspace not destroyed or a home key still owed, binds an EFS removal to their own access point by
// id, and records the request in the removal's trail with their GitHub user id), holds their workspace
// starts in that organisation, and waits for an operator's `billet workspaces homes remove` to carry it
// out or `abandon` to decline it. Nothing here, nor anything the control plane runs, carries it out.

// homeTargetOf is where an owner's home is to be removed from: its backend, the place a removal is
// admitted at, for EFS the file system the ledger records the owner's access point on, which the
// admission reads (alloc.RequestHomeRemoval), and for CephFS the home's incarnation as the cluster answers it,
// "" for a home it proves absent (#2278). An *api.Refusal is an answer for the person; any other error is
// could-not-tell.
type homeTargetOf func(ctx context.Context, owner agentauth.Owner) (ownerHome, error)

// ownerHome is where an owner's home is, for their own request to remove it: its backend and place, an EFS home's
// file system, and a CephFS home's incarnation, generation and guard as the cluster answered them (#2278, #2244).
type ownerHome struct {
	backend, place, fileSystem string
	ceph                       ceph.HomeState
}

// refuseHomeRemovedAlready is a request after a removal of the owner's home there was carried out, before
// any start gave them another.
var refuseHomeRemovedAlready = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
	Message: "your home there was removed already, and none has been given you since"}

// refuseNoAccessPoint is an owner the ledger records no EFS access point for: whatever their home holds is
// an operator's to see to, by the command that lists the file system.
var refuseNoAccessPoint = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
	Message: "no access point of yours is recorded there, so billet cannot remove your home from here; an " +
		"operator can see to it"}

// ownerHomeTarget is homeTargetOf for cfg's homes, which name a backend. An EFS home is
// named by its file system alone: its access point is the one the ledger records for the owner, read where
// the request is admitted, never one listed or described, so a person's request asks nothing of EFS.
func ownerHomeTarget(cfg *config.Config, deployment string) (homeTargetOf, error) {
	return ownerHomeTargetWith(cfg, deployment, func(cephfs config.CephFSHomesConfig, deployment string) (cephFSHomeReader,
		func(), error,
	) {
		homes, err := NewCephFSHomes(cephfs, deployment)
		if err != nil {
			return nil, nil, err
		}

		return homes, homes.Close, nil
	})
}

// ownerHomeTargetWith is ownerHomeTarget reading a CephFS home through the client open makes, which a test
// replaces.
//
// THE DEPLOYMENT'S IDENTITY IS THE CONTROLLER'S, deployment, the one it claimed the ledger as (#2278): a home is
// named from it, and one read from the identity file again, at the edge's build or at each request, could name
// another subvolume, whose absence would bind a request to none while the owner's home is there. Where none is
// given (a harness with no plane) it is read once, here, never minted; an identity directory holding none builds
// no edge.
func ownerHomeTargetWith(cfg *config.Config, deployment string, open func(config.CephFSHomesConfig, string) (
	cephFSHomeReader, func(), error),
) (homeTargetOf, error) {
	switch cfg.HomesBackend() {
	case config.HomesEFS:
		efs := *cfg.Server.Workspaces.Homes.EFS

		return func(context.Context, agentauth.Owner) (ownerHome, error) {
			return ownerHome{backend: config.HomesEFS, place: config.EFSHomesPlace(efs.Region, efs.FileSystemID),
				fileSystem: efs.FileSystemID}, nil
		}, nil
	case config.HomesCephFS:
		if deployment == "" {
			read, err := homesDeployment(cfg.Server.IdentityDir, cfg.Server.DeploymentID)
			if err != nil {
				return nil, err
			}

			deployment = read
		}

		return func(ctx context.Context, owner agentauth.Owner) (ownerHome, error) {
			homes, closeHomes, err := open(*cfg.Server.Workspaces.Homes.CephFS, deployment)
			if err != nil {
				return ownerHome{}, err
			}
			defer closeHomes()

			place, state, err := cephFSOwnerTarget(ctx, homes, owner)

			return ownerHome{backend: config.HomesCephFS, place: place, ceph: state}, err
		}, nil
	default:
		return nil, fmt.Errorf("%w: server.workspaces.homes names no backend", ErrHomeRemovalUnavailable)
	}
}

// cephFSHomeReader is what an owner's CephFS request reads of the cluster: CephFSHomes, or a test's.
type cephFSHomeReader interface {
	Where(ctx context.Context) (string, error)
	State(ctx context.Context, owner agentauth.Owner) (ceph.HomeState, error)
}

// cephFSOwnerTarget is where owner's CephFS home is: the place the cluster is reached at, and the home there now by
// its incarnation (#2278), "" on proof it is absent, and its generation and guard (#2244), so the request is bound
// to it and never carried out against one made again under its name, nor one given again since. Anything that
// could not be read is could-not-tell.
func cephFSOwnerTarget(ctx context.Context, homes cephFSHomeReader, owner agentauth.Owner) (string, ceph.HomeState,
	error,
) {
	place, err := homes.Where(ctx)
	if err != nil {
		return "", ceph.HomeState{}, err
	}

	state, err := homes.State(ctx, owner)
	if err != nil {
		return "", ceph.HomeState{}, err
	}

	return place, state, nil
}

var (
	refuseNoHomes = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "this deployment keeps no homes"}
	refuseNoHomeHere = &api.Refusal{Status: http.StatusNotFound, Code: api.CodeNotFound,
		Message: "no home of yours in that organisation"}
	refuseHomeUnread = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: "where your home is could not be read; ask again later"}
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
		e.logger().Warn("whether an owner's home's removal is open could not be read", "org", org, "user",
			owner.ID, "error", err)

		return api.HomeRemovalRecord{}, refuseHomeUnread
	case found:
		return homeRemovalRecordOf(&open), nil
	}

	home, err := e.homeTarget(ctx, agentauth.Owner{Org: org, User: owner.ID})
	if err != nil {
		// A REFUSAL IS THE PERSON'S ANSWER; ANYTHING ELSE IS COULD-NOT-TELL, said apart and never as a refusal.
		if refused, ok := errors.AsType[*api.Refusal](err); ok {
			return api.HomeRemovalRecord{}, refused
		}

		e.logger().Warn("where an owner's home is could not be read for its removal", "org", org, "user", owner.ID,
			"error", err)

		return api.HomeRemovalRecord{}, refuseHomeUnread
	}

	var r alloc.HomeRemoval

	if home.backend == config.HomesCephFS {
		r, err = e.a.RequestCephFSHomeRemoval(ctx, org, owner.ID, home.place, home.ceph.Incarnation,
			alloc.HomeGuard{Generation: home.ceph.Generation, Guarded: home.ceph.Guarded})
	} else {
		r, err = e.a.RequestHomeRemoval(ctx, org, owner.ID, home.backend, home.place, home.fileSystem, "")
	}

	switch {
	case errors.Is(err, alloc.ErrNoAccessPointRecorded):
		return api.HomeRemovalRecord{}, refuseNoAccessPoint
	case errors.Is(err, alloc.ErrHomeReadStale):
		// COULD-NOT-TELL WHAT IS THERE NOW, never a refusal, nor a claim the owner has no home.
		return api.HomeRemovalRecord{}, refuseHomeUnread
	case errors.Is(err, alloc.ErrHomeAlreadyRemoved):
		// IN WORDS OF ITS OWN, never the access point the ledger names.
		return api.HomeRemovalRecord{}, refuseHomeRemovedAlready
	case errors.Is(err, alloc.ErrHomeRemovalRefused):
		return api.HomeRemovalRecord{}, &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
			Message: strings.TrimPrefix(err.Error(), alloc.ErrHomeRemovalRefused.Error()+": ")}
	case err != nil:
		// COULD-NOT-TELL, said apart and never as a refusal.
		e.logger().Warn("an owner's request to remove their home could not be admitted", "org", org, "user",
			owner.ID, "error", err)

		return api.HomeRemovalRecord{}, refuseHomeUnread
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

	// THE ONE OPEN, READ AS ITSELF.
	open, found, err := e.a.OpenHomeRemoval(ctx, org, owner.ID)

	switch {
	case err != nil:
		return api.HomeRemovalRecord{}, false, err
	case found:
		return homeRemovalRecordOf(&open), true, nil
	}

	// ELSE THE ONE WHOSE MOVE THE TRAIL RECORDS LAST, by its sequence, never by a time two removals may share.
	events, err := e.a.HomeRemovalEvents(ctx, org, owner.ID, 1)
	if err != nil {
		return api.HomeRemovalRecord{}, false, err
	}

	if len(events) == 1 {
		r, found, err := e.a.HomeRemoval(ctx, events[0].RemovalID)

		switch {
		case err != nil:
			return api.HomeRemovalRecord{}, false, err
		case !found:
			return api.HomeRemovalRecord{}, false, fmt.Errorf("app: removal %s, which the trail names, is not "+
				"recorded", events[0].RemovalID)
		}

		return homeRemovalRecordOf(&r), true, nil
	}

	// A LEDGER WHOSE REMOVALS ALL PREDATE THE TRAIL (migration 168): its newest, as it records them.
	all, err := e.a.HomeRemovals(ctx, org, owner.ID, 1)
	if err != nil || len(all) == 0 {
		return api.HomeRemovalRecord{}, false, err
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
