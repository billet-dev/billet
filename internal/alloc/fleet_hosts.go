package alloc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// FleetHost is one host the fleet still expects to answer, as its deployment's admins see it
// (#519 phase 5): what it contributes, what is charged to it now, and whether it is live and
// taking work. Every figure is the ledger's charge, never a reading of the host's load.
type FleetHost struct {
	Name     string
	Provider config.ProviderKind
	Site     string
	// Live is whether the host is in contact; CordonedAt is when an operator stopped it taking
	// new work, empty when none did.
	Live       bool
	CordonedAt string
	// VCPU and Memory are what the host contributes, as its last registration said.
	VCPU   int
	Memory config.ByteSize
	// ChargedVCPU and ChargedMemory are what its open leases and workspace computes hold now;
	// JobLeases is how many leases of a tier it holds, and Computes how many workspace computes
	// (a workspace's VM, a golden's build, a browser session).
	ChargedVCPU   int
	ChargedMemory config.ByteSize
	JobLeases     int
	Computes      int
}

// FleetHosts lists every host the fleet still expects to answer, offline ones included and
// decommissioned ones not, with what is charged to each, in one statement (ListFleetHosts says
// why). A charge on no registered host (a lease not yet placed) is no host's and is left out.
func (a *Allocator) FleetHosts(ctx context.Context) ([]FleetHost, error) {
	var out []FleetHost

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListFleetHosts(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the fleet's hosts: %w", err)
		}

		out = make([]FleetHost, 0, len(rows))
		for i := range rows {
			row := &rows[i]

			provider := config.ProviderKind(row.Provider)
			if !provider.Valid() {
				return fmt.Errorf("alloc: registered node %q has unknown provider %q", row.Name, row.Provider)
			}
			out = append(out, FleetHost{Name: row.Name, Provider: provider, Site: row.Site, Live: row.Live == 1,
				CordonedAt: row.CordonedAt, VCPU: int(row.TotalVcpu), Memory: config.ByteSize(row.TotalMemory),
				ChargedVCPU: int(row.ChargedVcpu), ChargedMemory: config.ByteSize(row.ChargedMemory),
				JobLeases: int(row.JobLeases), Computes: int(row.Computes)})
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}

// TierQueue is one tier's queue as its listener last published it: when, what, or that what it
// published could not be read. ObservedAt empty is a tier whose listener has published nothing.
type TierQueue struct {
	Tier       string
	ObservedAt string
	Unreadable bool
	Listener   ListenerCapacity
}

// TierQueues reads every tier's last published queue, and nothing else of its capacity: the
// fleet's viewers ask every few seconds, and a queue needs none of the headroom a capacity
// report computes. A failed read is an error; a snapshot that does not decode is Unreadable.
func (a *Allocator) TierQueues(ctx context.Context) ([]TierQueue, error) {
	labels := make([]string, 0, len(a.tiers))
	for label := range a.tiers {
		labels = append(labels, label)
	}
	slices.Sort(labels)

	out := make([]TierQueue, 0, len(labels))
	err := a.db.View(ctx, func(q querier) error {
		for _, label := range labels {
			queue := TierQueue{Tier: label}
			row, err := state.ReadQueries(q).ReadListenerCapacity(ctx, label)
			switch {
			case errors.Is(err, sql.ErrNoRows):
			case err != nil:
				return fmt.Errorf("alloc: read tier %s's queue: %w", label, err)
			default:
				queue.ObservedAt = row.ObservedAt
				if err := json.Unmarshal([]byte(row.Snapshot), &queue.Listener); err != nil {
					queue.Unreadable, queue.Listener = true, ListenerCapacity{}
				}
			}
			out = append(out, queue)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}
