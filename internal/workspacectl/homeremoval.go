package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
)

// AN OPERATOR'S OR AN OWNER'S REMOVAL OF AN EFS HOME IS CARRIED OUT HERE (#1465), on the
// controller alone, once the ledger admitted it (alloc.BeginHomeRemoval: nothing of the owner's
// runs, and no start gives them a home while it is open). Each pass takes the oldest open
// removal: the owner's own access point, proved and minted for the removal; a node that attaches
// EFS homes asked to empty the home through it, within its bound; and once a node answers it
// emptied, the access point deleted and proved gone by id. Only then is the removal recorded
// done. Anything else leaves it open, its detail saying what could not be told, for a later
// pass; nothing is ever recorded done on a guess.

// HomeRemover is a Homes that carries out a removal of an owner's home (#1465): the home a
// removal empties, with a credential minted for it, or false for an owner never given one; and
// the owner's access point deleted and proved gone, nil only on that proof. Where is the place a
// removal is admitted and proved at.
type HomeRemover interface {
	RemovalHome(ctx context.Context, owner agentauth.Owner, removal string) (nodeapi.HomeDelivery, bool, error)
	DeleteHome(ctx context.Context, owner agentauth.Owner) error
	Where() string
}

// homeEmptyAsk bounds one ask of a node to empty a home: the node's own bound, 45 s, and room for
// its command loop to reach it. A home its bound did not empty is answered partial, and the next
// pass goes on.
const homeEmptyAsk = 75 * time.Second

// homeRemovalRetry is how soon a removal a pass could not carry forward is asked again.
const homeRemovalRetry = time.Minute

// removeHomes carries the oldest open EFS removal forward by one step.
func (c *Controller) removeHomes(ctx context.Context) error {
	if c.homes == nil || c.homes.Backend() != config.HomesEFS {
		return nil
	}

	remover, ok := c.homes.(HomeRemover)
	if !ok {
		return nil
	}

	open, err := c.alloc.OpenHomeRemovals(ctx, config.HomesEFS, 100)
	if err != nil {
		return err
	}

	now := c.now()

	for _, r := range open {
		if next, waiting := c.homeRemovals[r.ID]; waiting && now.Before(next) {
			continue
		}

		done, err := c.removeHome(ctx, remover, r)
		if err != nil {
			c.homeRemovals[r.ID] = c.now().Add(homeRemovalRetry)

			// WHAT COULD NOT BE TOLD IS SAID ON THE REMOVAL, for its operator to read.
			if noteErr := c.alloc.NoteHomeRemoval(context.WithoutCancel(ctx), r.ID, err.Error()); noteErr != nil {
				return errors.Join(err, noteErr)
			}

			return fmt.Errorf("home removal %s: %w", r.ID, err)
		}

		if done {
			delete(c.homeRemovals, r.ID)
		}

		// ONE REMOVAL A PASS: each holds the pass for its node's bound at most.
		return nil
	}

	return nil
}

// removeHome carries r one step forward, and says whether it is done.
func (c *Controller) removeHome(ctx context.Context, remover HomeRemover, r alloc.HomeRemoval) (bool, error) {
	// THE PLACE IT WAS ADMITTED AT, or nothing here proves anything of it.
	if r.Place != remover.Where() {
		return false, fmt.Errorf("this removal was admitted at %s, and this control plane's homes are at %s; "+
			"abandon it (billet workspaces homes abandon)", r.Place, remover.Where())
	}

	owner := agentauth.Owner{Org: r.Org, User: r.User}

	home, found, err := remover.RemovalHome(ctx, owner, r.ID)
	if err != nil {
		return false, fmt.Errorf("the owner's home could not be made ready to empty: %w", err)
	}

	if !found {
		const never = "the owner was never given a home in this deployment: there is nothing to remove"

		return true, c.alloc.FinishHomeRemoval(context.WithoutCancel(ctx), r.ID, never)
	}

	answer, node, err := c.emptyHome(ctx, *home.EFS)
	if err != nil {
		return false, err
	}

	switch answer.Outcome {
	case nodeapi.HomeEmptyPartial:
		return false, c.alloc.NoteHomeRemoval(context.WithoutCancel(ctx), r.ID, fmt.Sprintf("node %s removed %d "+
			"entries of the home and has more to remove; the next pass goes on", node, answer.Removed))
	case nodeapi.HomeEmptyStuck:
		return false, fmt.Errorf("node %s removed %d entries of the home and found one it could not remove, "+
			"or one on another file system; nothing is deleted while the home holds it", node, answer.Removed)
	}

	// EMPTIED, READ BACK BY THE NODE: only now is its access point deleted, and proved gone.
	if err := remover.DeleteHome(ctx, owner); err != nil {
		return false, fmt.Errorf("node %s emptied the home, and its access point is not yet proved gone: %w",
			node, err)
	}

	done := fmt.Sprintf("node %s emptied the home through the owner's own access point (%d entries removed in "+
		"its last pass), and the access point is proved gone by id; the home's empty directory is all that "+
		"remains", node, answer.Removed)

	return true, c.alloc.FinishHomeRemoval(context.WithoutCancel(ctx), r.ID, done)
}

// emptyHome asks one node that attaches EFS homes, at the wire that carries it, to empty home,
// and answers what it said and which node said it.
func (c *Controller) emptyHome(ctx context.Context, home nodeapi.EFSHomeDelivery,
) (nodeapi.HomeEmptiedAnswer, string, error) {
	nodes, err := c.alloc.WorkspaceNodes(ctx)
	if err != nil {
		return nodeapi.HomeEmptiedAnswer{}, "", err
	}

	var target *nodeplane.WorkspaceTarget

	for _, n := range nodes {
		t, ok := c.wire.WorkspaceTargetOf(n.Name)
		if ok && t.Wire >= nodeapi.VersionHomeEmpty && t.ServesHome(config.HomesEFS) {
			target = &t

			break
		}
	}

	if target == nil {
		return nodeapi.HomeEmptiedAnswer{}, "", fmt.Errorf("no node attaching EFS homes is at wire %d, which "+
			"empties one; upgrade one", nodeapi.VersionHomeEmpty)
	}

	askCtx, cancel := context.WithTimeout(ctx, homeEmptyAsk)
	defer cancel()

	res, _, err := c.Ask(askCtx, target.Node, nodeapi.CommandHomeEmpty, nodeapi.WorkspaceCommand{
		HomeEmpty: &nodeapi.HomeEmpty{EFS: &home}},
		nodeplane.WorkspaceDispatch{Incarnation: target.Incarnation, MinWire: nodeapi.VersionHomeEmpty})
	if err != nil {
		return nodeapi.HomeEmptiedAnswer{}, target.Node, fmt.Errorf("node %s was not asked to empty it: %w",
			target.Node, err)
	}

	// THE NODE'S WORDS ARE NOT QUOTED: its own log says why.
	if !res.OK || res.Workspace == nil || res.Workspace.HomeEmptied == nil {
		return nodeapi.HomeEmptiedAnswer{}, target.Node, fmt.Errorf("node %s could not tell what became of the "+
			"home; its own log says why", target.Node)
	}

	answer := *res.Workspace.HomeEmptied
	if err := answer.Check(); err != nil {
		return nodeapi.HomeEmptiedAnswer{}, target.Node, fmt.Errorf("node %s: %w", target.Node, err)
	}

	return answer, target.Node, nil
}
