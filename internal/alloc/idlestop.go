package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/state"
)

// IdleLedger is what a browser deployment's idle stop reads of the ledger (#2256), in one read
// transaction, so its parts are of one moment.
type IdleLedger struct {
	// OpenSessions, OpenComputes and OpenLeases count what is under way: browser sessions not
	// ended, workspace computes not proved gone (any kind, a browser golden's build among
	// them), and runner leases not ended, which a deployment that once ran jobs may still hold.
	OpenSessions, OpenComputes, OpenLeases int
	// Unsettled counts the goldens the reconciler still owes something: building, publishing,
	// retired or being removed.
	Unsettled int
	// RolloutOpen says a rollout is open; BarrierOpen that an operator's drain asked the
	// fleet's compute barrier; Cordons are every host held out of placement, an operator's
	// or an idle stop's own, each by the cordon that stands.
	RolloutOpen, BarrierOpen bool
	Cordons                  []IdleCordon
	// AdmissionOpen says admission is open: a sealed one is an operator's drain, with or
	// without its wait.
	AdmissionOpen bool
	// NextKeepAlive, NextWebhook and NextAlert are the earliest keep-alive slot not paused, and
	// the earliest attempt of a webhook delivery and of an alert notice still owed, zero for
	// none.
	NextKeepAlive, NextWebhook, NextAlert time.Time
	// Nodes are the hosts registered and not decommissioned.
	Nodes []IdleNode
}

// IdleCordon is one host's cordon: the host, when the cordon that stands was taken, and by whom.
type IdleCordon struct {
	Node, CordonedAt, Actor string
}

// IdleNode is one host as the idle stop reads it.
type IdleNode struct {
	Name     string
	Provider string
	Live     bool
	// Epoch is the host's present registration.
	Epoch int64
	// Claim is the upgrade claim the host's node last reported, as encoded, and Current says
	// it was reported under the host's present registration; a claim from an earlier one is
	// not the host's now.
	Claim   string
	Current bool
	// Inventory says the host's node reported what it runs under its present registration, and
	// Running how many instances it said; a node that runs anything, the ledger's or not, is
	// not idle.
	Inventory bool
	Running   int
	// InventoryAt is when that report arrived, which a sweep whose listing failed never moves.
	InventoryAt time.Time
}

// ErrIdleUnreadable is a time the ledger holds that is no time: a due slot or delivery written
// empty, which sorts before every real one and would hide it.
var ErrIdleUnreadable = errors.New("alloc: a due time the ledger holds is not one")

// IdleLedger reads what the idle stop decides from.
func (a *Allocator) IdleLedger(ctx context.Context) (IdleLedger, error) {
	var out IdleLedger

	err := a.db.View(ctx, func(tx querier) error {
		out = IdleLedger{}
		q := state.ReadQueries(tx)

		sessions, err := q.ListOpenBrowserSessions(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list open browser sessions: %w", err)
		}

		computes, err := q.ListOpenWorkspaceComputes(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list open workspace computes: %w", err)
		}

		// LEASES AND COMPUTES TOGETHER, as the deployment's committed usage counts them, so a
		// runner left from an earlier configuration that ran jobs is counted as held.
		usage, err := q.TotalUsage(ctx)
		if err != nil {
			return fmt.Errorf("alloc: read the deployment's usage: %w", err)
		}

		goldens, err := q.ListUnsettledGoldens(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list unsettled goldens: %w", err)
		}

		out.OpenSessions, out.OpenComputes, out.Unsettled = len(sessions), len(computes), len(goldens)
		out.OpenLeases = int(usage.Leases) - len(computes)

		switch _, err := q.ReadRolloutInState(ctx, "open"); {
		case err == nil:
			out.RolloutOpen = true
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: read the open rollout: %w", err)
		}

		switch _, err := q.ReadComputeBarrier(ctx); {
		case err == nil:
			out.BarrierOpen = true
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: read the compute barrier: %w", err)
		}

		keepAlive, err := q.ReadEarliestBrowserKeepAlive(ctx)
		if err != nil {
			return fmt.Errorf("alloc: read the earliest keep-alive: %w", err)
		}

		if out.NextKeepAlive, err = earliestAt(keepAlive.Slots, keepAlive.NextAt); err != nil {
			return fmt.Errorf("the earliest keep-alive: %w", err)
		}

		webhook, err := q.ReadEarliestOwedWebhookDelivery(ctx)
		if err != nil {
			return fmt.Errorf("alloc: read the earliest webhook delivery: %w", err)
		}

		if out.NextWebhook, err = earliestAt(webhook.Deliveries, webhook.NextAt); err != nil {
			return fmt.Errorf("the earliest webhook delivery: %w", err)
		}

		alert, err := q.ReadEarliestPendingAlertNotice(ctx)
		if err != nil {
			return fmt.Errorf("alloc: read the earliest alert notice: %w", err)
		}

		if out.NextAlert, err = earliestAt(alert.Notices, alert.NextAt); err != nil {
			return fmt.Errorf("the earliest alert notice: %w", err)
		}

		admission, err := q.ReadAdmission(ctx)
		if err != nil {
			return fmt.Errorf("alloc: read admission: %w", err)
		}

		out.AdmissionOpen = admission.Mode == "open"

		cordoned, err := q.ListCordonedNodes(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list cordoned nodes: %w", err)
		}

		nodes, err := q.ListNodeGuestContracts(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list nodes: %w", err)
		}

		for idx := range nodes {
			n := nodes[idx]
			if n.DecommissionedAt != "" {
				continue
			}

			claim, err := q.ReadNodeUpgradeClaim(ctx, n.Name)
			if err != nil {
				return fmt.Errorf("alloc: read node %s's upgrade claim: %w", n.Name, err)
			}

			node := IdleNode{
				Name: n.Name, Provider: n.Provider, Live: n.Live == 1, Epoch: claim.Epoch,
				Claim: claim.UpgradeClaim, Current: claim.UpgradeClaimEpoch == claim.Epoch,
			}

			switch inv, err := q.ReadNodeInventoryReport(ctx, n.Name); {
			case errors.Is(err, sql.ErrNoRows):
			case err != nil:
				return fmt.Errorf("alloc: read node %s's inventory: %w", n.Name, err)
			default:
				node.Inventory, node.Running = inv.NodeEpoch == claim.Epoch, int(inv.Running)

				if node.InventoryAt, err = time.Parse(timestampFormat, inv.ReceivedAt); err != nil {
					return fmt.Errorf("%w: node %s's inventory arrived at %q", ErrIdleUnreadable, n.Name, inv.ReceivedAt)
				}
			}

			out.Nodes = append(out.Nodes, node)
		}

		// EVERY CORDON, of a host decommissioned too: a forced decommission keeps the cordon
		// an operator took, and an operator's cordon is an operator at work.
		for _, c := range cordoned {
			out.Cordons = append(out.Cordons, IdleCordon{Node: c.Name, CordonedAt: c.CordonedAt, Actor: c.CordonActor})
		}

		return nil
	})

	return out, err
}

// earliestAt reads one earliest time of count rows: none for none, and one that is not a time
// an error, never none.
func earliestAt(count int64, raw string) (time.Time, error) {
	if count == 0 {
		return time.Time{}, nil
	}

	// A ZERO TIME IS NONE TO EVERY READER, so one written is as unreadable as one written empty.
	at, err := time.Parse(timestampFormat, raw)
	if err != nil || at.IsZero() {
		return time.Time{}, fmt.Errorf("%w: %d rows, the earliest %q", ErrIdleUnreadable, count, raw)
	}

	return at, nil
}
