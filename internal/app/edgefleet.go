package app

import (
	"context"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/config"
)

// fleetOption is the API's fleet where server.edge.fleet names its viewers, and none elsewhere,
// so a deployment that names nobody shows it to nobody.
func fleetOption(cfg *config.Config, a *alloc.Allocator) (api.Option, bool) {
	if cfg.Server == nil || cfg.Server.Edge == nil || cfg.Server.Edge.Fleet == nil {
		return nil, false
	}
	edge := cfg.Server.Edge

	return api.WithFleet(&edgeFleet{jobs: a, server: cfg.Server, now: time.Now}, edge.FleetViewer,
		edge.Fleet.OrgAdmins), true
}

// fleetLedger is what the fleet reads of the ledger.
type fleetLedger interface {
	FleetHosts(ctx context.Context) ([]alloc.FleetHost, error)
	TierQueues(ctx context.Context) ([]alloc.TierQueue, error)
	NodeCacheStores(ctx context.Context) ([]alloc.NodeCacheStore, error)
}

var _ fleetLedger = (*alloc.Allocator)(nil)

// edgeFleet is the deployment's fleet as its viewers see it (#519 phase 5): each host and what
// is charged to it, and each tier's queue, from the ledger, never from a host's load.
type edgeFleet struct {
	jobs   fleetLedger
	server *config.ServerConfig
	now    func() time.Time
}

// Fleet reads the hosts, then the tiers' queues. The two are separate reads of the ledger, a
// moment apart; each is consistent in itself.
func (f *edgeFleet) Fleet(ctx context.Context) (api.Fleet, error) {
	readAt := f.now()

	hosts, err := f.jobs.FleetHosts(ctx)
	if err != nil {
		return api.Fleet{}, err
	}
	tiers, err := f.jobs.TierQueues(ctx)
	if err != nil {
		return api.Fleet{}, err
	}
	stores, err := f.jobs.NodeCacheStores(ctx)
	if err != nil {
		return api.Fleet{}, err
	}

	out := api.Fleet{MaxVCPU: f.server.MaxVCPU, MaxMemoryBytes: int64(f.server.MaxMemory),
		ReadAt: readAt.UTC().Format(time.RFC3339), Hosts: make([]api.FleetHost, 0, len(hosts)),
		Tiers: make([]api.FleetTier, 0, len(tiers))}
	for _, h := range hosts {
		out.Hosts = append(out.Hosts, api.FleetHost{Name: h.Name, Provider: string(h.Provider), Site: h.Site,
			State: hostState(h), CordonedAt: h.CordonedAt, VCPU: h.VCPU, MemoryBytes: int64(h.Memory),
			ChargedVCPU: h.ChargedVCPU, ChargedMemoryBytes: int64(h.ChargedMemory), JobLeases: h.JobLeases,
			Computes: h.Computes})
	}
	for i := range tiers {
		t := &tiers[i]
		row := api.FleetTier{Tier: t.Tier, ObservedAt: t.ObservedAt, Unread: t.Unreadable}
		if !row.Unread {
			row.Waiting, row.WaitingSince = t.Listener.Waiting, t.Listener.WaitingSince
			row.HostShortage, row.Refusal = t.Listener.HostShortage, t.Listener.Refusal
		}
		out.Tiers = append(out.Tiers, row)
	}
	// A HOST NO LONGER IN THE FLEET says nothing of it: its store's last word is left with it.
	members := make(map[string]bool, len(hosts))
	for i := range hosts {
		members[hosts[i].Name] = true
	}
	out.Stores = make([]api.FleetStore, 0, len(stores))
	for i := range stores {
		s := &stores[i]
		if !members[s.Node] {
			continue
		}
		out.Stores = append(out.Stores, api.FleetStore{Node: s.Node, Store: s.Store, State: s.State,
			Since: stamp(s.Since), ReportedAt: stamp(s.ReceivedAt), Failures: s.Failures, Reason: api.FleetStoreReason(s.Reason),
			Live: s.Live})
	}

	return out, nil
}

// stamp is a time in RFC 3339 in UTC, empty for none.
func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}

	return t.UTC().Format(time.RFC3339)
}

// hostState words a host's liveness and cordon: offline first, since a host not in contact is
// neither serving nor draining anything the ledger can see.
func hostState(h alloc.FleetHost) api.FleetHostState {
	switch {
	case !h.Live:
		return api.HostOffline
	case h.CordonedAt != "":
		return api.HostDraining
	default:
		return api.HostServing
	}
}
