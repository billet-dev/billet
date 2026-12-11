package alloc

import (
	"context"
	"fmt"
	"sort"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
)

// FleetHost is one host the fleet still expects to answer, as its deployment's admins see it
// (#519 phase 5): what it contributes, what is charged to it now, and whether it is live and
// taking work. Every figure is the ledger's charge, never a reading of the host's load.
type FleetHost struct {
	Name     string
	Provider config.ProviderKind
	Site     string
	// Live is whether the host is in contact; Cordoned is when an operator stopped it taking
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
// decommissioned ones not, with what is charged to each, all read in one snapshot so a host's
// charge is never added to another moment's contribution. A charge on no registered host (a
// lease not yet placed) is no host's and is left out.
func (a *Allocator) FleetHosts(ctx context.Context) ([]FleetHost, error) {
	var out []FleetHost

	err := a.db.View(ctx, func(q querier) error {
		reads := state.ReadQueries(q)

		registered, err := reads.ListRegisteredNodes(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list registered nodes: %w", err)
		}
		contributing, err := reads.ListContributingNodes(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list contributing nodes: %w", err)
		}
		charged, err := reads.UsageByNodeAndTier(ctx)
		if err != nil {
			return fmt.Errorf("alloc: total each host's charge: %w", err)
		}
		cordoned, err := reads.ListCordonedNodes(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list cordoned nodes: %w", err)
		}

		hosts := map[string]*FleetHost{}
		for _, row := range registered {
			if row.DecommissionedAt != "" {
				continue
			}
			provider := config.ProviderKind(row.Provider)
			if !provider.Valid() {
				return fmt.Errorf("alloc: registered node %q has unknown provider %q", row.Name, row.Provider)
			}
			hosts[row.Name] = &FleetHost{Name: row.Name, Provider: provider, Site: row.Site, Live: row.Live == 1}
		}
		for _, row := range contributing {
			if h := hosts[row.Name]; h != nil {
				h.VCPU, h.Memory = int(row.TotalVcpu), config.ByteSize(row.TotalMemory)
			}
		}
		for _, row := range charged {
			h := hosts[row.Node]
			if h == nil {
				continue
			}
			h.ChargedVCPU += int(row.Vcpu)
			h.ChargedMemory += config.ByteSize(row.Memory)
			// A WORKSPACE COMPUTE IS A ROW OF TIER '' (UsageByNodeAndTier): it is no tier's.
			if row.Tier == "" {
				h.Computes += int(row.Leases)
			} else {
				h.JobLeases += int(row.Leases)
			}
		}
		for _, row := range cordoned {
			if h := hosts[row.Name]; h != nil {
				h.CordonedAt = row.CordonedAt
			}
		}

		out = make([]FleetHost, 0, len(hosts))
		for _, h := range hosts {
			out = append(out, *h)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })

		return nil
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}
