package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// unrestorableEvery is the least time between two rebuilds asked for one scope's golden no host
// can restore (#1928): hosts on different builds may each call a golden another's, a rebuild among
// them, so a rebuild on their word is bounded, and so is one that failed or was refused.
const unrestorableEvery = 6 * time.Hour

// unrestorable rebuilds, by itself and whatever server.workspaces.goldens.rebuild says, the golden
// a create would start from once no host can restore it any more (#1928), as when its hosts booted
// another kernel since its capture: each repository's newest, and the newest base golden of
// server.workspaces.base_image. It decides on alloc.GoldenUnrestorable's proof alone, asks at most
// once every unrestorableEvery a scope, never while a build of its scope is settling or the
// rebuild loop builds one, and within max_concurrent_builds; and it retires the golden only once
// its rebuild is published, so a rebuild that fails leaves it, said by billet status with what the
// build said.
//
// A REPOSITORY'S GOLDEN IS BUILT AT ITS DEFAULT BRANCH, as an operator's build of it is, its
// repository proved again by GitHub's ids and its declaration admitted again, refused and never
// adjusted; one that records no declaration is built of its image alone again, since the ledger
// does not say whether it was built plain or its repository declared none then. A base golden is
// built at its image. Each is built with the image, shape and network an operator named that the
// golden it replaces records.
func (r *Rebuilds) unrestorable(ctx context.Context, settings config.GoldenSettings) error {
	published, err := r.alloc.PublishedGoldens(ctx)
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

	// A WAIT IS KEPT ONLY FOR A GOLDEN STILL JUDGED.
	judged := make(map[string]bool, len(candidates))
	for i := range candidates {
		judged[candidates[i].ID] = true
	}

	for id := range r.unrestorableWaits {
		if !judged[id] {
			delete(r.unrestorableWaits, id)
		}
	}

	// EVERY GOLDEN, FAILED AND REMOVED AMONG THEM, read only once one is found unrestorable, so a
	// rebuild that failed still holds the next to its bound.
	var all []workspace.Golden

	for i := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}

		g := &candidates[i]

		if until, ok := r.unrestorableWaits[g.ID]; ok && now.Before(until) {
			continue
		}

		// REFUSED FOR STORAGE, ASKED AGAIN ONLY ONCE ROOM IS FREED (#516 stage 4c).
		if held, err := r.storage.holds(ctx, r.alloc, unrestorableKey(g.ID), "", now); held || err != nil {
			if err != nil {
				return err
			}

			continue
		}

		// A BUILD OF ITS SCOPE THAT BUILDS HOLDS IT, the rebuild loop's among them: it answers this too,
		// and two builds of one scope would race to be its newest. A rebuild that loop only owes does not,
		// since it may wait for rebuilds to be on, its interval or a declaration that opts in, which a
		// golden no workspace is placed from cannot: the loop's ask waits for this one instead, and
		// decides its own again once this is the newest.
		if settlingOf(g, unsettled) {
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

		if all == nil {
			if all, err = r.alloc.Goldens(ctx, true, alloc.MaxRebuildsRead); err != nil {
				return errors.Join(append(errs, err)...)
			}
		}

		if recentRebuildIn(g, all, now) {
			continue
		}

		// THE CAP READ BEFORE GITHUB IS ASKED: the rebuilds the rebuild loop moved to building, and
		// these, each still building, the ones this pass asked among them.
		count, err := r.alloc.GoldenRebuildsBuilding(ctx)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		count += unrestorableBuilding(unsettled)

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
		case refusedForStorage(err):
			r.log.Warn("a golden no host can restore waits for storage to be rebuilt; it is asked again once room "+
				"is freed", "golden", g.ID, "scope", g.Scope, "reason", err)

			if herr := r.storage.hold(ctx, r.alloc, unrestorableKey(g.ID), "", now.Add(unrestorableEvery)); herr != nil {
				return herr
			}
		case err != nil:
			// REFUSED, asked again only after the bound, since its admission asked GitHub; THE LEDGER'S
			// OWN NO, a write that failed, after a poll. Each is said.
			wait := settings.Poll
			if errors.Is(err, alloc.ErrWorkspaceRefused) {
				wait = unrestorableEvery
			}

			r.unrestorableWaits[g.ID] = now.Add(wait)
			r.log.Warn("a golden no host can restore could not be rebuilt; it stays published, and no workspace "+
				"of it is placed", "golden", g.ID, "scope", g.Scope, "error", err, "retry_at",
				r.unrestorableWaits[g.ID])
		default:
			// THE REBUILD COUNTS AT ONCE for the rest of the pass: its scope builds, and was rebuilt now.
			unsettled = append(unsettled, rebuild)
			all = append([]workspace.Golden{rebuild}, all...)

			delete(r.unrestorableWaits, g.ID)
			r.log.Info("a golden no host can restore is being rebuilt", "golden", g.ID, "scope", g.Scope,
				"rebuild", rebuild.ID, "node", rebuild.Node)
		}
	}

	return errors.Join(errs...)
}

// unrestorableBuilding counts the rebuilds of goldens no host could restore still building among
// unsettled.
func unrestorableBuilding(unsettled []workspace.Golden) int {
	n := 0

	for i := range unsettled {
		if _, ok := workspace.UnrestorableRebuildOf(unsettled[i].RequestedBy); ok && stillBuilding(&unsettled[i]) {
			n++
		}
	}

	return n
}

// retireReplaced settles every published rebuild of a golden no host could restore (#1928): the golden
// it replaced is retired only once it is published, so one whose rebuild failed stays published and
// said; and a rebuild a golden of its scope asked after it was published beside (an operator's, say) is
// retired with it, as the rebuild loop's superseded one is, so the later choice stays the newest. It
// answers the goldens it retired.
func (r *Rebuilds) retireReplaced(ctx context.Context, published []workspace.Golden) ([]error, map[string]bool) {
	byID := make(map[string]*workspace.Golden, len(published))
	for i := range published {
		byID[published[i].ID] = &published[i]
	}

	var errs []error

	retired := map[string]bool{}

	retire := func(id, why string, rebuild *workspace.Golden) {
		if retired[id] {
			return
		}

		if err := r.alloc.RetireGolden(ctx, id); err != nil {
			errs = append(errs, fmt.Errorf("retire golden %s (%s): %w", id, why, err))

			return
		}

		retired[id] = true
		r.log.Info("a golden was retired: "+why, "golden", id, "rebuild", rebuild.ID, "scope", rebuild.Scope)
	}

	for i := range published {
		rebuild := &published[i]

		of, ok := workspace.UnrestorableRebuildOf(rebuild.RequestedBy)
		if !ok {
			continue
		}

		if old := byID[of]; old != nil && sameScope(old, rebuild) {
			retire(of, "no host could restore it, and its rebuild is published", rebuild)
		}

		if supersededBy(rebuild, published) {
			retire(rebuild.ID, "a golden of its scope asked after it is published", rebuild)
		}
	}

	return errs, retired
}

// supersededBy says whether a golden of rebuild's lineage asked after it was published before it: the
// later choice, which the rebuild, published after it, would otherwise displace as its lineage's
// newest. Another size's golden is no later choice of this one's (#519).
// One published after the rebuild is its scope's newest already, and retires nothing. Times that do not
// read supersede nothing.
func supersededBy(rebuild *workspace.Golden, published []workspace.Golden) bool {
	asked, err := time.Parse(time.RFC3339Nano, rebuild.CreatedAt)
	if err != nil {
		return false
	}

	settled, err := time.Parse(time.RFC3339Nano, rebuild.PublishedAt)
	if err != nil {
		return false
	}

	for i := range published {
		p := &published[i]
		if p.ID == rebuild.ID || !sameLineage(p, rebuild) {
			continue
		}

		at, err := time.Parse(time.RFC3339Nano, p.CreatedAt)
		if err != nil || !at.After(asked) {
			continue
		}

		if pub, err := time.Parse(time.RFC3339Nano, p.PublishedAt); err == nil && !pub.After(settled) {
			return true
		}
	}

	return false
}

// sameScope says whether a and b are goldens of one scope: of one repository by GitHub's id, whatever
// its name is now, or, for any other kind, of one scope exactly, since an image's name is.
func sameScope(a, b *workspace.Golden) bool {
	if a.Kind != b.Kind {
		return false
	}

	if a.Kind == workspace.GoldenRepository {
		return a.RepositoryID > 0 && a.RepositoryID == b.RepositoryID
	}

	return a.Scope == b.Scope
}

// sameLineage says whether a and b are goldens of one lineage: of one scope, and, for a repository's,
// of one shape (#519), since each size its repository declares is a golden of its own.
func sameLineage(a, b *workspace.Golden) bool {
	if !sameScope(a, b) {
		return false
	}

	return a.Kind != workspace.GoldenRepository || (a.VCPU == b.VCPU && a.Memory == b.Memory)
}

// createsStartFrom is every golden a create would start from now: each repository's newest of each
// size it declares (#519), or its newest where it declares none, and the
// newest base golden of server.workspaces.base_image, none of them retired.
func (r *Rebuilds) createsStartFrom(published []workspace.Golden, retired map[string]bool) ([]workspace.Golden, error) {
	repositories := map[int64]*ownGoldens{}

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
				repositories[g.RepositoryID] = &ownGoldens{}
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

	// EVERY SIZE'S NEWEST (#519), each a golden a create may start from.
	for _, own := range repositories {
		starting, err := own.starting()
		if err != nil {
			return nil, err
		}

		out = append(out, starting...)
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

		if sameScope(u, g) {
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

// recentRebuildIn says whether a rebuild of a golden no host could restore was asked for g's lineage
// within unrestorableEvery, whatever became of it, g itself among them: the bound read from the ledger,
// so a restart keeps it, and held by lineage, so a rebuild its hosts call another's too is never rebuilt
// at once in turn, and one size failing again and again never takes another size's turn (#519). A rebuild's time that does not read is the ledger's fault, and holds the next.
func recentRebuildIn(g *workspace.Golden, all []workspace.Golden, now time.Time) bool {
	for i := range all {
		a := &all[i]
		if _, ok := workspace.UnrestorableRebuildOf(a.RequestedBy); !ok || !sameLineage(a, g) {
			continue
		}

		at, err := time.Parse(time.RFC3339Nano, a.CreatedAt)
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
