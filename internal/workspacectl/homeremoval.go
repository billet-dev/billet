package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
)

// AN OPERATOR'S OR AN OWNER'S REMOVAL OF AN EFS HOME IS CARRIED OUT HERE (#1465), on the
// controller alone, once the ledger admitted it (alloc.BeginHomeRemoval: nothing of the owner's
// runs, and no start gives them a home while it is open), bound at its admission to one access
// point, its target (migration 167), which is all it ever acts on: never one it finds or makes.
// Each pass takes the open removal least recently attempted, and carries it one step:
//
//   - admitted: its target proved the owner's home and a credential minted for it; the dispatch
//     recorded, with the window it may run in, only if the removal is still where it was read;
//     a node that attaches EFS homes asked to empty the home through it, by the window's end;
//     and the removal moved to emptied only on the node's word that it read the root back empty.
//   - emptied: the target deleted and proved gone by id, and only then the removal done.
//
// Anything else leaves it open, its detail saying what could not be told; nothing is ever
// recorded done on a guess. A target gone before the removal emptied it leaves the removal
// open for its operator, since what the file system keeps there can no longer be reached.

// HomeRemover is a Homes that carries out a removal of an owner's home (#1465), through target
// alone: the home a removal empties, with a credential minted for it, or gone for a target EFS
// answers not found by id; and target deleted, gone only on that answer. Where is the place a
// removal is admitted and proved at.
type HomeRemover interface {
	RemovalHome(ctx context.Context, owner agentauth.Owner, removal, target string) (nodeapi.HomeDelivery, bool,
		error)
	DeleteHome(ctx context.Context, target string) (bool, error)
	Where() string
	// FileSystem is the homes' file system, which a node's probe proves it reaches.
	FileSystem() string
	// RemovalAuthority reads target's removal tag (efshome.TagRemoval) against authority, the value the
	// removal's current authorization carries (alloc.HomeRemoval.AuthorityTag), and answers what it
	// says, and the tag it carries for AuthorityOther; an error is could-not-tell.
	RemovalAuthority(ctx context.Context, target, authority string) (RemovalAuthority, string, error)
}

// homeEmptyProbeStale is how old a node's probe of the file system may be for it to be asked to
// empty a home there: three of the controller's probes missed, as billet check reads it.
const homeEmptyProbeStale = 30 * time.Minute

// The bounds of one removal's step (#1465). homeEmptyWindow is what a dispatch is given, ended on
// the node by its NotAfter; homeEmptyAsk is how long the plane waits for its answer, past the
// window by the node's command loop's reach; homeEmptyFence is when the dispatch may no longer
// run at all, recorded before it is sent, which an abandonment waits out; and homeRemovalStep
// bounds the whole step, so the controller's serial pass is held no longer.
const (
	homeEmptyWindow = 60 * time.Second
	homeEmptyAsk    = 75 * time.Second
	homeEmptyFence  = 2 * time.Minute
	homeRemovalStep = 100 * time.Second
)

// How soon a removal is carried on again: after a step that could not tell or found the home
// stuck, and after one that removed part of the home.
const (
	homeRemovalRetry   = time.Minute
	homeRemovalPartial = 15 * time.Second
	// homeRemovalHeld is the wait after a dispatch that could not tell or found the home stuck:
	// long past its fence, so an operator has a window to abandon it.
	homeRemovalHeld = 10 * time.Minute
)

// RemovalAuthority is what a removal's access point says of its authority (#1465): its operator's
// command tags the access point with the removal's id, and its abandon takes the tag off first, so a
// row whose authority ended (abandoned, or a ledger restored from before that) finds none.
// AuthorityUnknown, the zero value, refuses.
type RemovalAuthority int

const (
	// AuthorityUnknown is an access point that could not be read: nothing is done.
	AuthorityUnknown RemovalAuthority = iota
	// AuthorityHeld is an access point tagged with this removal's id.
	AuthorityHeld
	// AuthorityMissing is an access point carrying no removal's tag.
	AuthorityMissing
	// AuthorityOther is an access point tagged with another removal's id.
	AuthorityOther
	// AuthorityGone is an access point EFS answers is gone, by its id.
	AuthorityGone
)

// removeHomes carries the least recently attempted open EFS removal forward by one step.
func (c *Controller) removeHomes(ctx context.Context) error {
	if c.homes == nil || c.homes.Backend() != config.HomesEFS {
		return nil
	}

	remover, ok := c.homes.(HomeRemover)
	if !ok {
		return nil
	}

	open, err := c.alloc.OpenHomeRemovals(ctx, config.HomesEFS, 1000)
	if err != nil {
		return err
	}

	now := c.now()

	// WHAT THIS PROCESS WAITS ON FOR A REMOVAL NO LONGER OPEN IS FORGOTTEN.
	listed := map[string]bool{}
	for i := range open {
		listed[open[i].ID] = true
	}

	for id := range c.homeRemovals {
		if !listed[id] {
			delete(c.homeRemovals, id)
		}
	}

	for id := range c.homeRemovalTried {
		if !listed[id] {
			delete(c.homeRemovalTried, id)
		}
	}

	for id := range c.homeRemovalStepped {
		if !listed[id] {
			delete(c.homeRemovalStepped, id)
		}
	}

	for id := range c.homeRemovalDeleted {
		if !listed[id] {
			delete(c.homeRemovalDeleted, id)
		}
	}

	// LEAST RECENTLY STEPPED FIRST, by this process's own record, so removals held for a reason of their
	// own (an authority their access point does not carry) never keep one that can go on from its turn.
	slices.SortStableFunc(open, func(x, y alloc.HomeRemoval) int {
		return c.homeRemovalStepped[x.ID].Compare(c.homeRemovalStepped[y.ID])
	})

	for i := range open {
		r := &open[i]
		if next, waiting := c.homeRemovals[r.ID]; waiting && now.Before(next) {
			continue
		}

		c.homeRemovalStepped[r.ID] = now

		stepCtx, cancel := context.WithTimeout(ctx, homeRemovalStep)
		wait, err := c.removeHome(stepCtx, remover, *r)

		cancel()

		if wait > 0 {
			c.homeRemovals[r.ID] = c.now().Add(wait)
		} else {
			delete(c.homeRemovals, r.ID)
		}

		if err != nil {
			// WHAT COULD NOT BE TOLD IS SAID ON THE REMOVAL, for its operator to read.
			noteCtx, cancelNote := context.WithTimeout(context.WithoutCancel(ctx), homeProbeRecordBudget)
			noteErr := c.alloc.NoteHomeRemoval(noteCtx, r.ID, err.Error())

			cancelNote()

			return errors.Join(fmt.Errorf("home removal %s: %w", r.ID, err), noteErr)
		}

		// ONE REMOVAL A PASS: each holds the pass for its step's bound at most.
		return nil
	}

	return nil
}

// removeHome carries r one step forward, and says how long to wait before the next; an error is
// what could not be told, said on the removal.
func (c *Controller) removeHome(ctx context.Context, remover HomeRemover, r alloc.HomeRemoval,
) (time.Duration, error) {
	// THE PLACE IT WAS ADMITTED AT, or nothing here proves anything of it.
	if r.Place != remover.Where() {
		return homeRemovalRetry, fmt.Errorf("this removal was admitted at %s, and this control plane's homes are "+
			"at %s; abandon it (billet workspaces homes abandon)", r.Place, remover.Where())
	}

	if r.Target == "" {
		return homeRemovalRetry, errors.New("this removal names no access point to remove; running " +
			"`billet workspaces homes remove` again finishes it")
	}

	// ITS AUTHORITY IS ON ITS ACCESS POINT (#1465), read before every dispatch and every delete: the
	// operator's command tags it with this removal's id and its abandon takes the tag off first, so a
	// row whose authority ended since (abandoned, or a ledger put back from before that) does nothing,
	// and neither does one whose access point could not be read.
	switch auth, other, err := remover.RemovalAuthority(ctx, r.Target, r.AuthorityTag()); {
	case err != nil:
		return homeRemovalHeld, fmt.Errorf("whether access point %s still carries this removal's authority could "+
			"not be told, so nothing is done: %w", r.Target, err)
	case auth == AuthorityHeld:
	case auth == AuthorityGone && r.Phase == alloc.HomeRemovalAdmitted:
		return homeRemovalRetry, fmt.Errorf("its access point %s is gone, and this removal did not empty the home "+
			"through it, so whatever the file system keeps there cannot be reached from here; abandon it (billet "+
			"workspaces homes abandon) and remove the home by hand", r.Target)
	case auth == AuthorityGone && c.homeRemovalDeleted[r.ID]:
		// EMPTIED, ITS DELETE SENT BY THIS PROCESS, AND ITS ACCESS POINT PROVED GONE BY THIS VERY READ: done,
		// with no delete sent again.
		record, cancel := context.WithTimeout(context.WithoutCancel(ctx), homeProbeRecordBudget)
		defer cancel()

		return 0, c.alloc.FinishHomeRemoval(record, r.ID, fmt.Sprintf("the home was emptied through the owner's "+
			"own access point %s, and the access point is proved gone by id; the home's empty directory is all "+
			"that remains", r.Target))
	case auth == AuthorityGone:
		// GONE, AND NOTHING HERE TOOK IT: a ledger put back from before its abandon, while the home held its
		// owner's files again, says emptied of a home nothing emptied since. Only its operator can say.
		return homeRemovalHeld, fmt.Errorf("its access point %s is gone, and nothing this control plane did since "+
			"it started deleted it, so whether the home was emptied before cannot be told; abandon it (billet "+
			"workspaces homes abandon) and see to the home by hand", r.Target)
	case auth == AuthorityMissing:
		return homeRemovalHeld, fmt.Errorf("access point %s carries no removal's authority: an abandon took it off, "+
			"or this ledger was put back from before that, so nothing is done; run `billet workspaces homes "+
			"remove` again to authorize it, or abandon it", r.Target)
	case auth == AuthorityOther:
		return homeRemovalHeld, fmt.Errorf("access point %s carries removal %s's authority, not this one's, so "+
			"nothing is done; abandon this one", r.Target, other)
	default:
		return homeRemovalHeld, fmt.Errorf("access point %s's removal authority could not be read, so nothing is "+
			"done", r.Target)
	}

	owner := agentauth.Owner{Org: r.Org, User: r.User}

	if r.Phase == alloc.HomeRemovalEmptied || r.Phase == alloc.HomeRemovalDeleting {
		return c.deleteTarget(ctx, remover, r)
	}

	home, gone, err := remover.RemovalHome(ctx, owner, r.ID, r.Target)

	switch {
	case err != nil:
		return homeRemovalRetry, fmt.Errorf("its access point %s could not be proved the owner's home: %w",
			r.Target, err)
	case gone:
		return homeRemovalRetry, fmt.Errorf("its access point %s is gone, and this removal did not empty the home "+
			"through it, so whatever the file system keeps there cannot be reached from here; abandon it (billet "+
			"workspaces homes abandon) and remove the home by hand", r.Target)
	}

	answer, node, err := c.emptyHome(ctx, remover, r, *home.EFS)

	switch {
	case err != nil && node != "":
		// DISPATCHED, AND NOTHING TOLD: another node is asked next, after the operator's window.
		c.homeRemovalTried[r.ID] = node

		return homeRemovalHeld, err
	case err != nil:
		return homeRemovalRetry, err
	}

	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), homeProbeRecordBudget)
	defer cancel()

	switch answer.Outcome {
	case nodeapi.HomeEmptyPartial:
		return homeRemovalPartial, c.alloc.NoteHomeRemoval(record, r.ID, fmt.Sprintf("node %s removed %d entries "+
			"of the home and has more to remove; the next pass goes on", node, answer.Removed))
	case nodeapi.HomeEmptyStuck:
		return homeRemovalHeld, fmt.Errorf("node %s removed %d entries of the home and found one it could not "+
			"remove, or one on another file system; nothing is deleted while the home holds it", node,
			answer.Removed)
	}

	// EMPTIED, READ BACK BY THE NODE: recorded so, only where it was read; its target's delete is
	// the next step.
	return 0, c.alloc.MarkHomeRemovalEmptied(record, r.ID, r.Target, fmt.Sprintf("node %s read the home back "+
		"empty through access point %s (%d entries removed in its last step); the access point is deleted next",
		node, r.Target, answer.Removed))
}

// deleteTarget deletes r's target once its home was emptied, its delete claimed first, so an abandon
// reserved since sends none and one reserved after waits it out, and records r done only on EFS's
// answer that the target is gone by id.
func (c *Controller) deleteTarget(ctx context.Context, remover HomeRemover, r alloc.HomeRemoval,
) (time.Duration, error) {
	// CLAIMED BEFORE EVERY DELETE, by a compare that also extends the window an abandonment waits out
	// past this step's bound: a removal abandoned since it was read is sent no delete.
	if err := c.alloc.ClaimHomeRemovalDeleting(ctx, r.ID, r.Target, c.now().Add(homeEmptyFence)); err != nil {
		return homeRemovalRetry, fmt.Errorf("the removal moved while it was read, so nothing was deleted: %w", err)
	}

	// WHAT THIS PROCESS ASKED, so its access point gone is this delete's proof and no other's.
	c.homeRemovalDeleted[r.ID] = true

	gone, err := remover.DeleteHome(ctx, r.Target)

	switch {
	case err != nil:
		return homeRemovalRetry, fmt.Errorf("the home is emptied, and its access point %s is not yet proved gone: %w",
			r.Target, err)
	case !gone:
		return homeRemovalPartial, fmt.Errorf("the home is emptied, and EFS still describes its access point %s "+
			"after its delete; asked again", r.Target)
	}

	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), homeProbeRecordBudget)
	defer cancel()

	return 0, c.alloc.FinishHomeRemoval(record, r.ID, fmt.Sprintf("the home was emptied through the owner's own "+
		"access point %s, and the access point is proved gone by id; the home's empty directory is all that "+
		"remains", r.Target))
}

// emptyHome asks one node that attaches EFS homes, at the wire that carries it and whose current
// process lately proved it reaches the file system, to empty r's home, once the dispatch is recorded
// with the window it may run in, and answers what it said and which node said it: another node than
// the one last tried for r, where there is one. The node is named only once the dispatch was
// recorded.
func (c *Controller) emptyHome(ctx context.Context, remover HomeRemover, r alloc.HomeRemoval,
	home nodeapi.EFSHomeDelivery,
) (nodeapi.HomeEmptiedAnswer, string, error) {
	nodes, err := c.alloc.WorkspaceNodes(ctx)
	if err != nil {
		return nodeapi.HomeEmptiedAnswer{}, "", err
	}

	probes, err := c.alloc.EFSHomeProbes(ctx)
	if err != nil {
		return nodeapi.HomeEmptiedAnswer{}, "", err
	}

	// ONLY THE CURRENT PROCESS'S ANSWER IS LISTED (alloc.EFSHomeProbes), so a node listed reached is.
	reached := map[string]bool{}

	for i := range probes {
		p := &probes[i]
		if p.FileSystem != remover.FileSystem() || c.now().Sub(p.ProbedAt) > homeEmptyProbeStale ||
			p.Unreadable != "" {
			continue
		}

		for _, t := range p.Targets {
			if t.Outcome == nodeapi.ProbeReached {
				reached[p.Node] = true
			}
		}
	}

	var candidates []nodeplane.WorkspaceTarget

	for i := range nodes {
		t, ok := c.wire.WorkspaceTargetOf(nodes[i].Name)
		if ok && t.Wire >= nodeapi.VersionHomeEmpty && t.ServesHome(config.HomesEFS) &&
			reached[t.Node] {
			candidates = append(candidates, t)
		}
	}

	if len(candidates) == 0 {
		return nodeapi.HomeEmptiedAnswer{}, "", fmt.Errorf("no node attaching EFS homes at wire %d, which empties "+
			"one, has lately proved it reaches %s; upgrade one, or see billet check's homes check",
			nodeapi.VersionHomeEmpty, remover.FileSystem())
	}

	// THE NEXT AFTER THE ONE LAST TRIED, in the candidates' order, round all of them, so a node that
	// can carry it out is reached however many before it keep failing.
	slices.SortFunc(candidates, func(x, y nodeplane.WorkspaceTarget) int { return strings.Compare(x.Node, y.Node) })

	target := &candidates[0]

	if last := c.homeRemovalTried[r.ID]; last != "" {
		for i := range candidates {
			if candidates[i].Node > last {
				target = &candidates[i]

				break
			}
		}
	}

	// RECORDED BEFORE IT IS SENT, and only where it was read: an abandonment meanwhile sends nothing,
	// and one after waits out the fence.
	now := c.now()
	notAfter := now.Add(homeEmptyWindow)

	if err := c.alloc.AttemptHomeRemoval(ctx, r.ID, alloc.HomeRemovalAdmitted, r.Target,
		now.Add(homeEmptyFence)); err != nil {
		return nodeapi.HomeEmptiedAnswer{}, "", fmt.Errorf("the removal moved while it was read, so nothing was "+
			"sent: %w", err)
	}

	askCtx, cancel := context.WithTimeout(ctx, homeEmptyAsk)
	defer cancel()

	res, _, err := c.Ask(askCtx, target.Node, nodeapi.CommandHomeEmpty, nodeapi.WorkspaceCommand{
		HomeEmpty: &nodeapi.HomeEmpty{EFS: &home, NotAfter: notAfter}},
		nodeplane.WorkspaceDispatch{Incarnation: target.Incarnation, MinWire: nodeapi.VersionHomeEmpty})
	if err != nil {
		return nodeapi.HomeEmptiedAnswer{}, target.Node, fmt.Errorf("node %s did not answer its emptying, which "+
			"may have run until %s: %w", target.Node, notAfter.UTC().Format(time.RFC3339), err)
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
