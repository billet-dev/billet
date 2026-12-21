package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
)

const (
	// lostRootsAPass bounds how many lost roots one pass asks for: a first pass after an upgrade finds every one a
	// deployment ever left, and each is several commands of its store.
	lostRootsAPass = 4
	// lostRootEvery is how often one lost root is asked for again while something stands in its way.
	lostRootEvery = 10 * time.Minute
	// lostRootTimeout bounds one ask: a few commands of the store. One cut short is asked again, and a discard that
	// finished after it is then found done.
	lostRootTimeout = 2 * time.Minute
)

// discardLostRoots asks a host of its store to discard each root disk a lost host left (#2336), a few a pass and the
// one asked longest ago first, recording what stood in the way of one and the host that proved one gone. Nothing
// waits for it but a generation that root carries: a store nobody can reach holds up no recovery and no destroy.
//
// A held one is passed over, but for a recovery's that nothing refused (recover), whose generations are given up.
func (c *Controller) discardLostRoots(ctx context.Context) error {
	roots, err := c.alloc.LostRoots(ctx)
	if err != nil {
		return err
	}

	asked := 0

	for i := range roots {
		r := &roots[i]

		if asked == lostRootsAPass {
			break
		}

		if !c.lostRootDue(r) {
			continue
		}

		asked++

		// ONE THAT GOT NO ANSWER ENDS THE PASS: the host or its store is not answering, and each ask more would hold up
		// every workspace's own work for as long again.
		if err := c.discardLostRoot(ctx, r); err != nil {
			return err
		}
	}

	return nil
}

// lostRootDue says whether r may be asked for now: nothing it carries is wanted, or its workspace's recovery was found
// refused by nothing at the epoch it is at, by this process; and it was not asked for within lostRootEvery. A time
// that cannot be read, or that is still to come, holds nothing.
func (c *Controller) lostRootDue(r *alloc.LostRoot) bool {
	if r.Held && (!r.Recovering || !c.recoveryAdmitted(r.Workspace, r.WorkspaceEpoch)) {
		return false
	}

	at, err := time.Parse(time.RFC3339Nano, r.AskedAt)
	since := c.now().Sub(at)

	return err != nil || since < 0 || since >= lostRootEvery
}

// lostRootHost is the host to ask of nodes, in order of name: the next after last, the one asked before, so a host that
// cannot answer for its store never keeps one that can from being asked.
func lostRootHost(nodes []string, last string) string {
	for _, n := range nodes {
		if n > last {
			return n
		}
	}

	return nodes[0]
}

// discardLostRoot asks one host for r and records its answer. An answer that never came is no proof: the root is
// asked for again, and one already gone then answers so.
func (c *Controller) discardLostRoot(ctx context.Context, r *alloc.LostRoot) error {
	nodes, err := c.storeNodes(ctx, r.Store, nodeapi.VersionLostRootDiscard)
	if err != nil {
		return err
	}

	if len(nodes) == 0 {
		return c.alloc.NoteLostRoot(ctx, r.Compute, "", fmt.Sprintf(
			"no host of its store at wire %d or newer is in contact to discard it", nodeapi.VersionLostRootDiscard))
	}

	slices.Sort(nodes)
	host := lostRootHost(nodes, r.AskedNode)

	gens, err := c.alloc.LostRootGenerations(ctx, r.Compute)
	if err != nil {
		return err
	}

	asking, cancel := context.WithTimeout(ctx, lostRootTimeout)
	defer cancel()

	res, _, err := c.Ask(asking, host, nodeapi.CommandLostRootDiscard, nodeapi.WorkspaceCommand{
		Compute: r.Compute, Store: r.Store, Generations: gens,
	}, nodeplane.WorkspaceDispatch{MinWire: nodeapi.VersionLostRootDiscard})

	switch {
	case err != nil:
		return errors.Join(fmt.Errorf("discard %s's lost root on %s: %w", r.Compute, host, err),
			c.alloc.NoteLostRoot(ctx, r.Compute, host, "its host's answer could not be told: "+err.Error()))
	case !res.OK:
		c.log.Warn("a lost host's root disk was not discarded", "compute", r.Compute, "store", r.Store, "asked", host,
			"why", res.Error)

		return c.alloc.NoteLostRoot(ctx, r.Compute, host, res.Error)
	}

	if err := c.alloc.FinishLostRoot(ctx, r.Compute, host); err != nil {
		return err
	}

	c.log.Info("discarded a lost host's root disk", "compute", r.Compute, "store", r.Store, "lost_with", r.Node,
		"by", host)

	return nil
}
