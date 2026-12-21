package workspacectl

import (
	"context"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/workspace"
)

// recover carries ws's recovery one step further (#1688, ADR-017's fallback): every VMM it still
// has is stopped on proof, the generations it gives up are discarded on their hosts with its
// checkout kept, and only then is it begun, from its repository's newest golden of the store its
// checkout is in, on a host of that store. Whatever cannot be told, and room, hold it, its checkout
// where it is and its capacity charged where it was; what waiting cannot change answers it, saying
// why, so its owner decides again.
func (c *Controller) recover(ctx context.Context, ws workspace.Workspace) error {
	// ADMITTED BY THIS PASS'S CHECKS OR NOT AT ALL (#2336): an earlier pass's yes stands for nothing once a later one
	// could not say it again, and the lost root is asked for after this in the same pass.
	if !c.recoveryDiscarded(ws) {
		c.forgetRecoveryAdmitted(ws.ID)
	}

	computes, err := c.alloc.WorkspaceComputesOf(ctx, ws.ID)
	if err != nil {
		return err
	}

	// EVERY VMM IT HAD IS PROVED GONE FIRST, through the proof a destroy is: one a suspend
	// that failed left running is stopped at its owner's asking, never left beside the next.
	charged := false

	var errs []error

	for idx := range computes {
		cmp := &computes[idx]
		if !cmp.Phase.Charged() {
			continue
		}

		charged = true

		if err := c.Stop(ctx, *cmp); err != nil {
			errs = append(errs, err)
		}
	}

	if charged {
		return errors.Join(errs...)
	}

	store := ""
	if len(computes) > 0 {
		store = computes[len(computes)-1].StoreID
	}

	if store == "" {
		return c.refuseRecovery(ctx, ws, "its checkout is in no store this deployment recorded")
	}

	// ITS SHAPE IS ITS GOLDEN'S, A REPOSITORY'S OR A BASE GOLDEN IT WAS RECOVERED ONTO (#519), and whether it
	// is kept is decided once, over every store, never by what one store's goldens declare, and from the
	// same read of the ledger the golden is chosen from: a recovery never changes its shape.
	want := sizeWant{Decided: true}
	if from, ferr := c.alloc.Golden(ctx, ws.GoldenID); ferr == nil {
		want.VCPU, want.Memory = from.VCPU, from.Memory
		want.Kept = from.Kind == workspace.GoldenRepository && from.Sizes != ""
	} else if !errors.Is(ferr, alloc.ErrGoldenNotFound) {
		return ferr
	}

	published, err := c.alloc.PublishedGoldens(ctx)
	if err != nil {
		return err
	}

	declared, err := declaresSizesAmong(published, ws.Repository, ws.RepositoryID)
	if err != nil {
		return err
	}

	// A SHAPE NOT ESTABLISHED WHERE SIZES ARE DECLARED is refused, never answered with any size.
	if declared && want.VCPU <= 0 {
		return c.refuseRecovery(ctx, ws, "its size cannot be read, its golden's record being gone, and "+
			ws.Repository+" declares sizes, so no golden of it can be chosen; build one and create the workspace again")
	}

	want.Kept = want.Kept || declared

	golden, err := c.newestGoldenAmong(published, ws.Repository, ws.RepositoryID, store, want)
	if errors.Is(err, errShapeKept) {
		return c.refuseRecovery(ctx, ws, fmt.Sprintf("no golden of %s of its size (%d vCPU and %s), nor a base "+
			"golden of it, is published in the store its checkout is in (%s); build the size there, then recover "+
			"it again", ws.Repository, want.VCPU, want.Memory, store))
	}

	if errors.Is(err, ErrNoGolden) {
		return c.refuseRecovery(ctx, ws, "no golden of "+ws.Repository+", nor a base golden, is published in the store "+
			"its checkout is in ("+store+"); build one, then recover it again")
	}

	if err != nil {
		return err
	}

	baseImage := ""
	if c.cfg != nil {
		baseImage = c.cfg.BaseImage
	}

	// NOTHING IS GIVEN UP FOR A RECOVERY THAT WOULD BE REFUSED (#2336): its beginning's own checks are asked first, and
	// only one that would begin, or that waits for room alone, discards its generations and the root its lost host left,
	// which carries one and whose discard its own waits for (discardLostRoots). What changes between the two is all that
	// can still refuse it after.
	if !c.recoveryDiscarded(ws) {
		if err := c.alloc.CanRecover(ctx, ws.ID, ws.Epoch, golden.ID, baseImage); err != nil &&
			(errors.Is(err, alloc.ErrGoldenStale) || !errors.Is(err, alloc.ErrNoCapacity)) {
			return c.recoveryNotBegun(ctx, ws, golden.ID, err)
		}

		c.noteRecoveryAdmitted(ws)

		done, err := c.discardForRecovery(ctx, ws)
		if err != nil || !done {
			return err
		}

		c.noteRecoveryDiscarded(ws)
	}

	if _, err := c.alloc.BeginRecover(ctx, ws.ID, ws.Epoch, golden.ID, baseImage, c.recoveryResumes(ws)); err != nil {
		return c.recoveryNotBegun(ctx, ws, golden.ID, err)
	}

	c.forgetRecoveryDiscarded(ws.ID)

	return nil
}

// recoveryNotBegun answers why ws's recovery from golden did not begin, or would not: refused where waiting would not
// carry it out, and otherwise left to the next pass.
func (c *Controller) recoveryNotBegun(ctx context.Context, ws workspace.Workspace, golden string, err error) error {
	switch {
	case errors.Is(err, alloc.ErrGoldenStale):
		// A GOLDEN NO HOST CAN RESTORE ANY MORE is rebuilt, never waited for.
		return c.refuseRecovery(ctx, ws, err.Error())
	case errors.Is(err, alloc.ErrNoCapacity):
		// ROOM IS WAITED FOR, and said each pass.
		c.log.Warn("a workspace's recovery waits for room", "workspace", ws.ID, "golden", golden, "error", err)

		return nil
	case errors.Is(err, alloc.ErrFenced):
		// THE WORKSPACE MOVED SINCE IT WAS READ: the next pass reads it again.
		return nil
	case errors.Is(err, alloc.ErrWorkspaceRefused):
		return c.refuseRecovery(ctx, ws, err.Error())
	}

	return err
}

// refuseRecovery answers ws's recovery, which waiting would not carry out, saying why, so its owner
// decides again; its generations are as they were, unless what refused it came only after its checks had passed.
func (c *Controller) refuseRecovery(ctx context.Context, ws workspace.Workspace, why string) error {
	c.forgetRecoveryDiscarded(ws.ID)
	c.log.Warn("a workspace's recovery was refused", "workspace", ws.ID, "why", why)

	return c.alloc.RefuseRecover(ctx, ws.ID, ws.Epoch, "its recovery was refused: "+why)
}

// recoveryGenerations are the generations a recovery gives up, which may hold their hosts: one
// given up before, by an earlier recovery or an abort, or consumed by a resume, holds nothing a
// recovery discards again.
func recoveryGenerations(gens []workspace.Generation) []workspace.Generation {
	var out []workspace.Generation

	for idx := range gens {
		switch gens[idx].State {
		case workspace.GenerationWriting, workspace.GenerationComplete, workspace.GenerationEligible,
			workspace.GenerationClaimed:
			out = append(out, gens[idx])
		}
	}

	return out
}

// discardForRecovery discards the generations ws's recovery gives up on the hosts that hold them,
// its checkout kept, so none holds its host's Firecracker or its image generation once its
// workspace has moved on: one whose host went away by an operator's decommission, or now registers
// another store, is discarded by another host of its store, as a destroy's is. It answers false,
// asking nothing more, while any host cannot be asked: a host below the wire that keeps a checkout
// is never asked, since it would discard it.
func (c *Controller) discardForRecovery(ctx context.Context, ws workspace.Workspace) (bool, error) {
	all, err := c.alloc.Generations(ctx, ws.ID)
	if err != nil {
		return false, err
	}

	gens := recoveryGenerations(all)

	byNode, stores := map[string][]string{}, map[string]string{}

	for idx := range gens {
		g := &gens[idx]
		byNode[g.Node] = append(byNode[g.Node], g.ID)
		stores[g.Node] = g.StoreID
	}

	for node, ids := range byNode {
		host := node

		target, ok := c.wire.WorkspaceTargetOf(node)
		moved, _ := c.nodeOnOtherStore(ctx, node, stores[node])

		switch {
		case !ok || moved:
			if !moved {
				gone, err := c.alloc.NodeDecommissioned(ctx, node)
				if err != nil || !gone {
					c.log.Warn("a workspace's recovery waits for the host that holds its generations", "workspace",
						ws.ID, "node", node)

					return false, err
				}
			}

			other, ok := c.discardHost(ctx, stores[node], nodeapi.VersionDiscardKeepVolume)
			if !ok {
				c.log.Warn("a workspace's recovery waits for a host of its store that discards its generations and "+
					"keeps its checkout", "workspace", ws.ID, "store", stores[node])

				return false, nil
			}

			host = other
		case target.Wire < nodeapi.VersionDiscardKeepVolume:
			c.log.Warn("a workspace's recovery waits for the node that holds its generations to discard them and "+
				"keep its checkout", "workspace", ws.ID, "node", node, "wire", target.Wire)

			return false, nil
		}

		res, _, err := c.Ask(ctx, host, nodeapi.CommandWorkspaceDiscard, nodeapi.WorkspaceCommand{
			Workspace: ws.ID, Volume: ws.Volume, Generations: ids, Store: stores[node], KeepVolume: true,
		}, nodeplane.WorkspaceDispatch{MinWire: nodeapi.VersionDiscardKeepVolume})
		if err != nil {
			return false, err
		}

		if !res.OK {
			return false, fmt.Errorf("discard its generations on %s: %s", host, res.Error)
		}
	}

	return true, nil
}

// recoveryDiscarded says whether ws's generations were discarded for its recovery at the epoch it
// is at: this process's own, so a restart discards them again, which a discard answers as done.
func (c *Controller) recoveryDiscarded(ws workspace.Workspace) bool {
	c.recoverMu.Lock()
	defer c.recoverMu.Unlock()

	epoch, ok := c.recoveries[ws.ID]

	return ok && epoch == ws.Epoch
}

// noteRecoveryDiscarded records that ws's generations were discarded at the epoch it is at.
func (c *Controller) noteRecoveryDiscarded(ws workspace.Workspace) {
	c.recoverMu.Lock()
	defer c.recoverMu.Unlock()

	if c.recoveries == nil {
		c.recoveries = map[string]int64{}
	}

	c.recoveries[ws.ID] = ws.Epoch
}

// forgetRecoveryDiscarded forgets id's discard, once its recovery is begun or answered.
func (c *Controller) forgetRecoveryDiscarded(id string) {
	c.recoverMu.Lock()
	delete(c.recoveries, id)
	delete(c.admitted, id)
	c.recoverMu.Unlock()
}

// pruneRecoveries forgets the discard of every workspace no longer recovering among open, so one
// removed or recovered elsewhere leaves nothing behind.
func (c *Controller) pruneRecoveries(open []workspace.Workspace) {
	recovering := map[string]bool{}

	for idx := range open {
		if open[idx].Request == workspace.RequestRecover {
			recovering[open[idx].ID] = true
		}
	}

	c.recoverMu.Lock()
	defer c.recoverMu.Unlock()

	for id := range c.recoveries {
		if !recovering[id] {
			delete(c.recoveries, id)
		}
	}

	for id := range c.admitted {
		if !recovering[id] {
			delete(c.admitted, id)
		}
	}
}

// noteRecoveryAdmitted records that nothing refused ws's recovery at the epoch it is at.
func (c *Controller) noteRecoveryAdmitted(ws workspace.Workspace) {
	c.recoverMu.Lock()
	defer c.recoverMu.Unlock()

	if c.admitted == nil {
		c.admitted = map[string]int64{}
	}

	c.admitted[ws.ID] = ws.Epoch
}

// forgetRecoveryAdmitted forgets that nothing refused id's recovery.
func (c *Controller) forgetRecoveryAdmitted(id string) {
	c.recoverMu.Lock()
	delete(c.admitted, id)
	c.recoverMu.Unlock()
}

// recoveryAdmitted says whether nothing refused the recovery of the workspace id at epoch: this process's own word,
// so a restart asks again before anything is given up.
func (c *Controller) recoveryAdmitted(id string, epoch int64) bool {
	c.recoverMu.Lock()
	defer c.recoverMu.Unlock()

	at, ok := c.admitted[id]

	return ok && at == epoch
}
