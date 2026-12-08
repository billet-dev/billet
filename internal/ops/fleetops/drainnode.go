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

// drainNode cordons one host (#1673) and, with wait, waits until every lease on it is
// gone: a lease closes only on its compute's proof, so the ledger's word is the proof. It
// stops nothing and ends nothing running. A host still holding a workspace compute is
// named and never called drained.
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

	for {
		held, err := a.NodeDrainState(ctx, node)
		if err != nil {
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

		if held.Leases == 0 {
			if len(held.Computes) == 0 {
				fmt.Fprintf(env.Stdout, "Drained: %s holds no lease and no workspace compute.\n", node)

				return nil
			}

			printNodeComputes(env.Stdout, node, held.Computes)

			return &cli.ExitError{Code: exitHostHoldsWork, Msg: fmt.Sprintf("%s is cordoned and holds no lease, "+
				"but %d workspace compute(s) still run there, which only an explicit request ends; it is not "+
				"drained", node, len(held.Computes))}
		}

		select {
		case <-waitCtx.Done():
			if errors.Is(waitCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
				return &cli.ExitError{Code: 2, Msg: fmt.Sprintf("%s still holds %d lease(s); it remains "+
					"cordoned", node, held.Leases)}
			}

			return &cli.ExitError{Code: 2, Msg: fmt.Sprintf("stopped waiting before %s finished draining; it "+
				"remains cordoned", node)}
		case <-poll.C:
		}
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
		fmt.Fprintf(env.Stdout, "cordoned: %s since %s by %s; nothing new is placed on it until `billet resume "+
			"--node %s`\n", c.Name, c.CordonedAt, c.CordonActor, c.Name)
	}
}
