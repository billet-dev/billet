package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/workspace"
)

// IdleLedger is what a browser deployment's idle stop reads of the ledger (#2256), in one read
// transaction, so its parts are of one moment.
type IdleLedger struct {
	// OpenSessions, OpenComputes and Building count what is under way: browser sessions not
	// ended, workspace computes not proved gone (any kind, a browser golden's build among
	// them), and goldens building or publishing.
	OpenSessions, OpenComputes, Building int
	// RolloutOpen says a rollout is open.
	RolloutOpen bool
	// NextKeepAlive and NextWebhook are the earliest keep-alive slot not paused and the
	// earliest attempt of a webhook delivery still owed, zero for none.
	NextKeepAlive, NextWebhook time.Time
	// Nodes are the hosts registered and not decommissioned.
	Nodes []IdleNode
}

// IdleNode is one host as the idle stop reads it.
type IdleNode struct {
	Name string
	Live bool
	// Claim is the upgrade claim the host's node last reported, as encoded, and Current says
	// it was reported under the host's present registration; a claim from an earlier one is
	// not the host's now.
	Claim   string
	Current bool
}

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

		goldens, err := q.ListUnsettledGoldens(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list unsettled goldens: %w", err)
		}

		out.OpenSessions, out.OpenComputes = len(sessions), len(computes)

		for idx := range goldens {
			switch workspace.GoldenState(goldens[idx].State) {
			case workspace.GoldenBuilding, workspace.GoldenPublishing:
				out.Building++
			}
		}

		switch _, err := q.ReadRolloutInState(ctx, "open"); {
		case err == nil:
			out.RolloutOpen = true
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: read the open rollout: %w", err)
		}

		if out.NextKeepAlive, err = earliestAt(ctx, q.ReadEarliestBrowserKeepAlive); err != nil {
			return fmt.Errorf("alloc: read the earliest keep-alive: %w", err)
		}

		if out.NextWebhook, err = earliestAt(ctx, q.ReadEarliestOwedWebhookDelivery); err != nil {
			return fmt.Errorf("alloc: read the earliest webhook delivery: %w", err)
		}

		nodes, err := q.ListNodeWireVersions(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list nodes: %w", err)
		}

		for idx := range nodes {
			if nodes[idx].DecommissionedAt != "" {
				continue
			}

			claim, err := q.ReadNodeUpgradeClaim(ctx, nodes[idx].Name)
			if err != nil {
				return fmt.Errorf("alloc: read node %s's upgrade claim: %w", nodes[idx].Name, err)
			}

			out.Nodes = append(out.Nodes, IdleNode{
				Name: nodes[idx].Name, Live: nodes[idx].Live == 1, Claim: claim.UpgradeClaim,
				Current: claim.UpgradeClaimEpoch == claim.Epoch,
			})
		}

		return nil
	})

	return out, err
}

// earliestAt reads one earliest time, ” being none.
func earliestAt(ctx context.Context, read func(context.Context) (string, error)) (time.Time, error) {
	raw, err := read(ctx)
	if err != nil || raw == "" {
		return time.Time{}, err
	}

	at, err := time.Parse(timestampFormat, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("a time the ledger holds is not one: %w", err)
	}

	return at, nil
}
