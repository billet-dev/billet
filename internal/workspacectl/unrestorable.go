package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// unrestorableEvery is the least time between two rebuilds asked of one golden no host can restore
// (#1928): hosts on different builds may each call a golden another's, so a rebuild on their word is
// bounded, and so is one that failed.
const unrestorableEvery = 6 * time.Hour

// unrestorable rebuilds, by itself and whatever server.workspaces.goldens.rebuild says, the golden a
// create would start from once no host can restore it any more (#1928), as when its hosts booted
// another kernel since its capture: each repository's newest, and the newest base golden of
// server.workspaces.base_image. It decides on alloc.GoldenUnrestorable's proof alone, asks at most
// once every unrestorableEvery a golden, never while a build of its scope is settling, and within
// max_concurrent_builds; and it retires the golden only once its rebuild is published, so a rebuild
// that fails leaves it, said by billet status with what the build said.
//
// A REPOSITORY'S GOLDEN IS BUILT AT ITS DEFAULT BRANCH, as an operator's build of it is, its
// repository proved again by GitHub's ids and its declaration admitted again, refused and never
// adjusted; one of its image alone stays its image alone. A base golden is built at its image. Each
// is built with the image, shape and network an operator named that the golden it replaces records.
func (r *Rebuilds) unrestorable(ctx context.Context, settings config.GoldenSettings) error {
	published, err := r.alloc.PublishedGoldens(ctx)
	if err != nil {
		return err
	}

	// FAILED AND REMOVED AMONG THEM, so a rebuild that failed still holds the next to its bound.
	all, err := r.alloc.Goldens(ctx, true, alloc.MaxRebuildsRead)
	if err != nil {
		return err
	}

	unsettled, err := r.alloc.UnsettledGoldens(ctx)
	if err != nil {
		return err
	}

	errs, retired := r.retireReplaced(ctx, published)

	candidates, err := r.createsStartFrom(published, retired)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}

	now := r.now()

	// ASKED IN THIS PASS, counted against the cap beside what was settling when it began.
	asked := 0

	for i := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}

		g := &candidates[i]

		if until, ok := r.unrestorableWaits[g.ID]; ok && now.Before(until) {
			continue
		}

		if settlingOf(g, unsettled) || recentRebuildOf(g, all, now) {
			continue
		}

		lost, err := r.alloc.GoldenUnrestorable(ctx, *g)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		if !lost {
			continue
		}

		// THE CAP READ BEFORE GITHUB IS ASKED: the rebuilds the rebuild loop moved to building, and
		// these, each still settling.
		count, err := r.alloc.GoldenRebuildsBuilding(ctx)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		count += asked

		for j := range unsettled {
			if _, ok := workspace.UnrestorableRebuildOf(unsettled[j].RequestedBy); ok && stillBuilding(&unsettled[j]) {
				count++
			}
		}

		if count >= settings.MaxConcurrentBuilds {
			r.unrestorableWaits[g.ID] = now.Add(settings.Poll)
			r.log.Info("a golden no host can restore waits for the deployment's cap to be rebuilt", "golden", g.ID,
				"scope", g.Scope, "building", count, "max_concurrent_builds", settings.MaxConcurrentBuilds)

			continue
		}

		rebuild, err := r.rebuildUnrestorable(ctx, g)

		switch {
		case err != nil && ctx.Err() != nil:
			return ctx.Err()
		case err != nil && (AdmissionWaits(err) || errors.Is(err, alloc.ErrNoCapacity)):
			r.unrestorableWaits[g.ID] = now.Add(settings.Poll)
			r.log.Info("a golden no host can restore waits to be rebuilt", "golden", g.ID, "scope", g.Scope,
				"reason", err)
		case err != nil:
			// REFUSED, OR THE LEDGER'S OWN NO: asked again only after the bound, since its admission
			// may have asked GitHub, and said each time.
			r.unrestorableWaits[g.ID] = now.Add(unrestorableEvery)
			r.log.Warn("a golden no host can restore could not be rebuilt; it stays published, and no workspace "+
				"of it is placed", "golden", g.ID, "scope", g.Scope, "error", err, "retry_at",
				r.unrestorableWaits[g.ID])
		default:
			asked++

			delete(r.unrestorableWaits, g.ID)
			r.log.Info("a golden no host can restore is being rebuilt", "golden", g.ID, "scope", g.Scope,
				"rebuild", rebuild.ID, "node", rebuild.Node)
		}
	}

	return errors.Join(errs...)
}

// retireReplaced retires every published golden a published rebuild replaced because no host could
// restore it (#1928): only then, so one whose rebuild failed stays published and said. It answers the
// goldens it retired.
func (r *Rebuilds) retireReplaced(ctx context.Context, published []workspace.Golden) ([]error, map[string]bool) {
	byID := make(map[string]*workspace.Golden, len(published))
	for i := range published {
		byID[published[i].ID] = &published[i]
	}

	var errs []error

	retired := map[string]bool{}

	for i := range published {
		rebuild := &published[i]

		of, ok := workspace.UnrestorableRebuildOf(rebuild.RequestedBy)
		if !ok {
			continue
		}

		old := byID[of]
		if old == nil || retired[of] || old.Kind != rebuild.Kind || old.Scope != rebuild.Scope {
			continue
		}

		if err := r.alloc.RetireGolden(ctx, of); err != nil {
			errs = append(errs, fmt.Errorf("retire golden %s, which %s replaced: %w", of, rebuild.ID, err))

			continue
		}

		retired[of] = true
		r.log.Info("a golden no host could restore was retired; its rebuild is published", "golden", of,
			"rebuild", rebuild.ID, "scope", rebuild.Scope)
	}

	return errs, retired
}

// createsStartFrom is every golden a create would start from now: each repository's newest, and the
// newest base golden of server.workspaces.base_image, none of them retired.
func (r *Rebuilds) createsStartFrom(published []workspace.Golden, retired map[string]bool) ([]workspace.Golden, error) {
	repositories := map[int64]*newestOf{}

	var base newestOf

	for i := range published {
		g := &published[i]
		if retired[g.ID] {
			continue
		}

		var err error

		switch {
		case g.Kind == workspace.GoldenRepository && g.RepositoryID > 0:
			if repositories[g.RepositoryID] == nil {
				repositories[g.RepositoryID] = &newestOf{}
			}

			err = repositories[g.RepositoryID].offer(g)
		case g.Kind == workspace.GoldenBase && r.cfg.BaseImage != "" && g.Image == r.cfg.BaseImage &&
			g.Scope == workspace.BaseScope(g.Image):
			err = base.offer(g)
		}

		if err != nil {
			return nil, err
		}
	}

	var out []workspace.Golden

	for _, n := range repositories {
		out = append(out, *n.golden)
	}

	if base.golden != nil {
		out = append(out, *base.golden)
	}

	return out, nil
}

// settlingOf says whether a build of g's scope is settling: an operator's, the rebuild loop's or one
// of these, each of which a create would start from once published.
func settlingOf(g *workspace.Golden, unsettled []workspace.Golden) bool {
	for i := range unsettled {
		u := &unsettled[i]
		if !stillBuilding(u) {
			continue
		}

		if u.Kind == g.Kind && strings.EqualFold(u.Scope, g.Scope) {
			return true
		}
	}

	return false
}

// stillBuilding says whether g is still being built or published: what holds a scope and the cap, which a
// failed build whose teardown is unsettled does not.
func stillBuilding(g *workspace.Golden) bool {
	return g.State == workspace.GoldenBuilding || g.State == workspace.GoldenPublishing
}

// recentRebuildOf says whether a rebuild of g was asked within unrestorableEvery, whatever became of
// it: the bound read from the ledger, so a restart keeps it. A rebuild's time that does not read is
// the ledger's fault, and holds the next.
func recentRebuildOf(g *workspace.Golden, all []workspace.Golden, now time.Time) bool {
	for i := range all {
		of, ok := workspace.UnrestorableRebuildOf(all[i].RequestedBy)
		if !ok || of != g.ID {
			continue
		}

		at, err := time.Parse(time.RFC3339Nano, all[i].CreatedAt)
		if err != nil || now.Before(at.Add(unrestorableEvery)) {
			return true
		}
	}

	return false
}

// rebuildUnrestorable admits and records g's rebuild.
func (r *Rebuilds) rebuildUnrestorable(ctx context.Context, g *workspace.Golden) (workspace.Golden, error) {
	network, err := namedNetwork(g)
	if err != nil {
		return workspace.Golden{}, fmt.Errorf("%w: golden %s's recorded network does not read: %w",
			alloc.ErrWorkspaceRefused, g.ID, err)
	}

	req := alloc.GoldenBuildRequest{Scope: g.Scope, Image: g.Image, VCPU: g.VCPU, Memory: g.Memory,
		RequestedBy: workspace.UnrestorableRebuildBy(g.ID), Network: network}

	var admitted alloc.GoldenBuildRequest

	switch g.Kind {
	case workspace.GoldenBase:
		req.Scope = ""
		admitted, err = AdmitBaseGolden(r.cfg, req)
	case workspace.GoldenRepository:
		req.Kind = workspace.GoldenRepository
		admitted, err = AdmitGoldenBuild(ctx, r.cfg, r.access, req, DeclarationRead{Plain: g.Application == ""})

		// THE REPOSITORY IT WAS BUILT FOR, by GitHub's id: a name that now names another is not it.
		if err == nil && admitted.RepositoryID != g.RepositoryID {
			err = fmt.Errorf("%w: %s is repository %d now, and its golden is %d's", alloc.ErrWorkspaceRefused,
				g.Scope, admitted.RepositoryID, g.RepositoryID)
		}
	default:
		err = fmt.Errorf("%w: a %q golden is not rebuilt here", alloc.ErrWorkspaceRefused, g.Kind)
	}

	if err != nil {
		return workspace.Golden{}, err
	}

	rebuild, _, err := r.alloc.RequestGoldenBuild(ctx, admitted)

	return rebuild, err
}

// namedNetwork is the network an operator named for g's build, which its rebuild keeps: for a golden
// built from a declaration, operatorsNetwork's; for one of its image alone, whatever it records.
func namedNetwork(g *workspace.Golden) (*workspace.Network, error) {
	if g.Application != "" {
		return operatorsNetwork(*g)
	}

	if g.Network == "" {
		return nil, nil //nolint:nilnil // none recorded is a state, not an error
	}

	n, err := workspace.ParseNetwork(g.Network)
	if err != nil {
		return nil, err
	}

	return &n, nil
}
