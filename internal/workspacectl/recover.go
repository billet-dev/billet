package workspacectl

import (
	"context"
	"errors"
	"fmt"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
)

// recover carries ws's recovery one step further (#1688, ADR-017's fallback): every VMM it still
// has is stopped on proof, its generations are discarded on their hosts with its checkout kept,
// and only then is it begun, from its repository's newest golden, on a host of the store its
// checkout is in. Whatever cannot be told holds it, its checkout where it is and its capacity
// charged where it was.
func (c *Controller) recover(ctx context.Context, ws workspace.Workspace) error {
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

	if !c.recoveryDiscarded(ws) {
		done, err := c.discardForRecovery(ctx, ws)
		if err != nil || !done {
			return err
		}

		c.noteRecoveryDiscarded(ws)
	}

	golden, err := c.newestGolden(ctx, ws.Repository, ws.RepositoryID)
	if err != nil {
		c.log.Warn("a workspace's recovery waits for a golden to start it from", "workspace", ws.ID, "error", err)

		return nil
	}

	if _, err := c.alloc.BeginRecover(ctx, ws.ID, ws.Epoch, golden.ID); err != nil {
		// ROOM, OR A GOLDEN OF THE STORE ITS CHECKOUT IS IN, IS WAITED FOR, and said each pass.
		if errors.Is(err, alloc.ErrNoCapacity) || errors.Is(err, alloc.ErrWorkspaceRefused) {
			c.log.Warn("a workspace's recovery waits", "workspace", ws.ID, "golden", golden.ID, "error", err)

			return nil
		}

		return err
	}

	c.forgetRecoveryDiscarded(ws.ID)

	return nil
}

// discardForRecovery discards ws's generations on the hosts that hold them, its checkout kept, so
// none holds its host's Firecracker or its image generation once its workspace has moved on: one
// whose host went away by an operator's decommission is discarded by another host of its store, as
// a destroy's is. It answers false, asking nothing more, while any host cannot be asked: a host
// below the wire that keeps a checkout is never asked, since it would discard it.
func (c *Controller) discardForRecovery(ctx context.Context, ws workspace.Workspace) (bool, error) {
	gens, err := c.alloc.Generations(ctx, ws.ID)
	if err != nil {
		return false, err
	}

	byNode, stores := map[string][]string{}, map[string]string{}

	for idx := range gens {
		g := &gens[idx]
		byNode[g.Node] = append(byNode[g.Node], g.ID)
		stores[g.Node] = g.StoreID
	}

	for node, ids := range byNode {
		host := node

		target, ok := c.wire.WorkspaceTargetOf(node)

		switch {
		case !ok:
			gone, err := c.alloc.NodeDecommissioned(ctx, node)
			if err != nil || !gone {
				c.log.Warn("a workspace's recovery waits for the host that holds its generations", "workspace",
					ws.ID, "node", node)

				return false, err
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

// forgetRecoveryDiscarded forgets id's discard, once its recovery is begun.
func (c *Controller) forgetRecoveryDiscarded(id string) {
	c.recoverMu.Lock()
	delete(c.recoveries, id)
	c.recoverMu.Unlock()
}
