package fleetops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
)

// exitHostHoldsWork is `billet drain --node --wait`'s answer for a host cordoned, its leases
// gone, and still holding workspaces, goldens or browser sessions: not drained, and not one
// waiting would end, since only an explicit request ends one (#1673).
const exitHostHoldsWork = 3

// drainNode cordons one host (#1673) and, with wait, waits until it is drained: no lease
// left on it, and the host's own proof that it runs nothing, a run of empty answers to
// the plane's inventory spanning the absence grace (alloc.RecordCordonClearance). The
// ledger's word alone is never drained, and could-not-tell (a host not in contact, too old
// to be asked, or not yet proved) is never 0. It stops nothing and ends nothing running. A
// host still holding a workspace compute is named and never called drained.
func drainNode(ctx context.Context, env cli.Env, cfgPath, node string, wait bool, timeout time.Duration) error {
	db, cfg, err := OpenLedgerForAdmission(ctx, cfgPath)
	if err != nil {
		return err
	}

	defer db.Close()

	a, err := app.NewAllocator(cfg, db)
	if err != nil {
		return fmt.Errorf("capacity allocator: %w", err)
	}

	if err := a.CordonNode(ctx, node, Actor(env)); err != nil {
		return err
	}

	// A CORDON ASKED AGAIN KEEPS THE FIRST, and says whose it is.
	if kept, err := a.NodeDrainState(ctx, node); err == nil && kept.CordonActor != Actor(env) {
		fmt.Fprintf(env.Stdout, "%s was already cordoned by %s at %s; that cordon stands.\n", node,
			kept.CordonActor, kept.CordonedAt)
	}

	fmt.Fprintf(env.Stdout, "Cordoned %s: nothing new is placed on it until `billet resume --node %s`, "+
		"whatever its process does. Nothing running on it was stopped.\n", node, node)

	waitCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc

		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	poll := time.NewTicker(drainPollInterval)
	defer poll.Stop()

	waitingOnProof := false

	for {
		held, err := a.NodeDrainState(waitCtx, node)
		if err != nil {
			if wait && waitCtx.Err() != nil {
				return &cli.ExitError{Code: 2, Msg: fmt.Sprintf("stopped waiting before %s was proved drained; it "+
					"remains cordoned", node)}
			}

			return err
		}

		// WITHOUT --wait THE CORDON IS THE ANSWER, whatever the host holds: it says what is
		// there and exits 0, as the deployment drain returns at once.
		if !wait {
			if held.Leases > 0 {
				fmt.Fprintf(env.Stdout, "%s still holds %d lease(s); `billet drain --node %s --wait` waits for them.\n",
					node, held.Leases, node)
			}
			printNodeComputes(env.Stdout, node, held.Computes)

			return nil
		}

		if held.Leases == 0 && len(held.Computes) > 0 {
			printNodeComputes(env.Stdout, node, held.Computes)

			return &cli.ExitError{Code: exitHostHoldsWork, Msg: fmt.Sprintf("%s is cordoned and holds no lease, "+
				"but %d workspace compute(s) still run there, which only an explicit request ends; it is not "+
				"drained", node, len(held.Computes))}
		}

		if held.Drained() {
			fmt.Fprintf(env.Stdout, "Drained: %s holds no lease and no workspace compute, and has said it runs "+
				"nothing for %s without a break.\n", node, alloc.CordonProofSpan)

			return nil
		}

		if held.Leases == 0 && !waitingOnProof {
			waitingOnProof = true
			fmt.Fprintf(env.Stdout, "No lease is left on %s; waiting for it to say it runs nothing for %s without "+
				"a break.\n", node, alloc.CordonProofSpan)
		}

		select {
		case <-waitCtx.Done():
			if errors.Is(waitCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
				return &cli.ExitError{Code: 2, Msg: notDrainedWhy(node, held) + "; it remains cordoned"}
			}

			return &cli.ExitError{Code: 2, Msg: fmt.Sprintf("stopped waiting before %s was proved drained; it "+
				"remains cordoned", node)}
		case <-poll.C:
		}
	}
}

// notDrainedWhy says why a host the wait ran out on is not drained: what the ledger still
// holds there, or why the host has not proved it runs nothing, each could-not-tell.
func notDrainedWhy(node string, held alloc.NodeDrain) string {
	switch {
	case held.Leases > 0:
		return fmt.Sprintf("%s still holds %d lease(s)", node, held.Leases)
	case !held.Live:
		return fmt.Sprintf("%s holds no lease, but it is not in contact, so it cannot be asked what it runs; "+
			"could not tell whether it is drained", node)
	case held.WireVersion > 0 && held.WireVersion < alloc.BarrierWireVersion:
		return fmt.Sprintf("%s holds no lease, but it speaks wire %d, below the %d that answers what it runs; "+
			"could not tell whether it is drained", node, held.WireVersion, alloc.BarrierWireVersion)
	default:
		return fmt.Sprintf("%s holds no lease, but has not yet said it runs nothing for %s without a break; "+
			"could not tell whether it is drained", node, alloc.CordonProofSpan)
	}
}

func printNodeComputes(w io.Writer, node string, computes []alloc.NodeCompute) {
	for _, c := range computes {
		owner := c.WorkspaceID
		if owner == "" {
			owner = c.GoldenID
		}
		fmt.Fprintf(w, "  %s still runs %s %s (%s, %s)\n", node, c.Kind, c.ID, owner, c.Phase)
	}
}

// resumeNode clears an operator's cordon of one host (#1673).
func resumeNode(ctx context.Context, env cli.Env, cfgPath, node string) error {
	db, cfg, err := OpenLedgerForAdmission(ctx, cfgPath)
	if err != nil {
		return err
	}

	defer db.Close()

	a, err := app.NewAllocator(cfg, db)
	if err != nil {
		return fmt.Errorf("capacity allocator: %w", err)
	}

	cleared, err := a.UncordonNode(ctx, node)
	if err != nil {
		return err
	}

	if !cleared {
		fmt.Fprintf(env.Stdout, "%s was not cordoned; nothing changed.\n", node)

		return nil
	}

	fmt.Fprintf(env.Stdout, "Resumed %s: it is placed on again, unless its pool host's release keeps it out.\n",
		node)

	return nil
}

// PrintCordoned says each host an operator cordoned, for `billet status`.
func PrintCordoned(ctx context.Context, env cli.Env, a *alloc.Allocator) {
	cordoned, err := a.CordonedNodes(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "cordoned hosts: could not tell: %v\n", err)

		return
	}

	for _, c := range cordoned {
		contact := ""
		if !c.Live {
			contact = " (not in contact, so it cannot be proved drained)"
		}

		fmt.Fprintf(env.Stdout, "cordoned: %s since %s by %s%s; nothing new is placed on it until `billet resume "+
			"--node %s`\n", c.Name, c.CordonedAt, c.CordonActor, contact, c.Name)
	}
}
