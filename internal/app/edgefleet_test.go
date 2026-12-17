package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/config"
)

// fakeFleetLedger answers the hosts and the tiers' reports it holds, or its errors.
type fakeFleetLedger struct {
	hosts     []alloc.FleetHost
	tiers     []alloc.TierQueue
	stores    []alloc.NodeCacheStore
	hostsErr  error
	tiersErr  error
	storesErr error
}

func (f *fakeFleetLedger) NodeCacheStores(context.Context) ([]alloc.NodeCacheStore, error) {
	return f.stores, f.storesErr
}

func (f *fakeFleetLedger) FleetHosts(context.Context) ([]alloc.FleetHost, error) {
	return f.hosts, f.hostsErr
}

func (f *fakeFleetLedger) TierQueues(context.Context) ([]alloc.TierQueue, error) {
	return f.tiers, f.tiersErr
}

// THE FLEET SAYS EACH HOST'S STATE AND EACH TIER'S QUEUE AS THE LEDGER HOLDS THEM (#519 phase
// 5): offline before draining, draining before serving; a queue that could not be read is said
// so, with nothing waiting read from it.
func TestTheEdgesFleetSaysEachHostsStateAndEachTiersQueue(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 12, 11, 21, 0, 0, 0, time.UTC)
	ledger := &fakeFleetLedger{
		hosts: []alloc.FleetHost{
			{Name: "a", Provider: config.ProviderFirecracker, Live: true, VCPU: 120, Memory: 480 * config.GiB,
				ChargedVCPU: 38, ChargedMemory: 148 * config.GiB, JobLeases: 6, Computes: 2},
			{Name: "b", Provider: config.ProviderFirecracker, Live: true, CordonedAt: "2026-12-11T20:00:00Z"},
			{Name: "c", Provider: config.ProviderTart, Live: false, CordonedAt: "2026-12-11T20:00:00Z"},
		},
		tiers: []alloc.TierQueue{
			{Tier: "large", ObservedAt: "2026-12-11T20:59:50Z", Unreadable: true,
				Listener: alloc.ListenerCapacity{Waiting: 9}},
			{Tier: "small", ObservedAt: "2026-12-11T20:59:58Z", Listener: alloc.ListenerCapacity{Waiting: 2,
				WaitingSince: "2026-12-11T20:57:00Z", HostShortage: true, Refusal: "no host has room"}},
		},
		stores: []alloc.NodeCacheStore{{Node: "a", Live: true, ReceivedAt: at.Add(-time.Minute),
			CacheStoreReport: alloc.CacheStoreReport{Store: "ceph", State: alloc.CacheStoreClosed,
				Since: at.Add(-time.Hour), Failures: 3}},
			// A HOST NO LONGER IN THE FLEET: its store's last word is left with it.
			{Node: "decommissioned", ReceivedAt: at, CacheStoreReport: alloc.CacheStoreReport{Store: "ceph",
				State: alloc.CacheStoreOpen, Since: at}}},
	}
	f := &edgeFleet{jobs: ledger, server: &config.ServerConfig{MaxVCPU: 180, MaxMemory: 512 * config.GiB},
		now: func() time.Time { return at }}

	got, err := f.Fleet(t.Context())
	if err != nil {
		t.Fatalf("Fleet: %v", err)
	}
	if got.MaxVCPU != 180 || got.MaxMemoryBytes != int64(512*config.GiB) || got.ReadAt != "2026-12-11T21:00:00Z" {
		t.Errorf("ceiling %d, %d, read at %q", got.MaxVCPU, got.MaxMemoryBytes, got.ReadAt)
	}
	want := []api.FleetHostState{api.HostServing, api.HostDraining, api.HostOffline}
	if len(got.Hosts) != len(want) {
		t.Fatalf("%d hosts, want %d", len(got.Hosts), len(want))
	}
	for i, h := range got.Hosts {
		if h.State != want[i] {
			t.Errorf("host %s is %s, want %s", h.Name, h.State, want[i])
		}
	}
	if a := got.Hosts[0]; a.ChargedVCPU != 38 || a.ChargedMemoryBytes != int64(148*config.GiB) || a.JobLeases != 6 ||
		a.Computes != 2 || a.Provider != "firecracker" {
		t.Errorf("host a = %+v", a)
	}

	if len(got.Tiers) != 2 || got.Tiers[0].Tier != "large" || got.Tiers[1].Tier != "small" {
		t.Fatalf("tiers = %+v, want large then small", got.Tiers)
	}
	if large := got.Tiers[0]; !large.Unread || large.Waiting != 0 {
		t.Errorf("an unreadable queue = %+v, want unread with nothing read from it", large)
	}
	if small := got.Tiers[1]; small.Unread || small.Waiting != 2 || !small.HostShortage ||
		small.Refusal != "no host has room" || small.ObservedAt != "2026-12-11T20:59:58Z" {
		t.Errorf("small = %+v", small)
	}

	if len(got.Stores) != 1 {
		t.Fatalf("stores = %+v, want a's", got.Stores)
	}
	if s := got.Stores[0]; s.Node != "a" || s.Store != "ceph" || s.State != "closed" || s.Failures != 3 || !s.Live ||
		s.Since != "2026-12-11T20:00:00Z" || s.ReportedAt != "2026-12-11T20:59:00Z" {
		t.Errorf("store = %+v", s)
	}

	for name, l := range map[string]*fakeFleetLedger{
		"hosts": {hostsErr: errors.New("locked")}, "tiers": {tiersErr: errors.New("locked")},
		"stores": {storesErr: errors.New("locked")},
	} {
		f := &edgeFleet{jobs: l, server: &config.ServerConfig{}, now: time.Now}
		if _, err := f.Fleet(t.Context()); err == nil {
			t.Errorf("a failed read of the %s answered a fleet", name)
		}
	}
}

// THE FLEET IS OFFERED ONLY WHERE server.edge.fleet NAMES ITS VIEWERS.
func TestTheFleetIsOfferedOnlyWhereItsViewersAreNamed(t *testing.T) {
	t.Parallel()

	for name, cfg := range map[string]*config.Config{
		"no server": {},
		"no edge":   {Server: &config.ServerConfig{}},
		"no fleet":  {Server: &config.ServerConfig{Edge: &config.EdgeConfig{}}},
	} {
		if _, ok := fleetOption(cfg, nil); ok {
			t.Errorf("%s: the fleet is offered", name)
		}
	}
	cfg := &config.Config{Server: &config.ServerConfig{Edge: &config.EdgeConfig{
		Fleet: &config.EdgeFleetConfig{Viewers: config.GitHubUserIDs{583231}}}}}
	if _, ok := fleetOption(cfg, nil); !ok {
		t.Error("a deployment naming a viewer does not offer the fleet")
	}
}
