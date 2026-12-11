package alloc

import (
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// A TIER THAT CONFIGURES ITS CACHES IS NOT PLACED ON A HOST TOO OLD TO HONOUR
// IT, so placement does not keep choosing a host the plane then refuses to
// launch on while a newer one sits idle. A legacy tier still uses every host.
func TestACacheConfiguredTierIsPlacedOnlyWhereItCanBeHonoured(t *testing.T) {
	t.Parallel()

	legacy := tier("legacy", 2, 4*config.GiB)
	configured := tier("configured", 2, 4*config.GiB)
	off := false
	configured.Cache = &config.TierCache{StickyDisks: &config.CacheToggle{Enabled: &off}}

	a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB},
		[]config.Tier{legacy, configured})

	old := testRegistration("old-host", config.ProviderFirecracker)
	old.WireMin, old.WireVersion, old.WireMax = 12, CacheAuthorityWireVersion-1, CacheAuthorityWireVersion-1
	if _, err := a.RegisterNode(t.Context(), old); err != nil {
		t.Fatalf("RegisterNode(old): %v", err)
	}

	if got := headroom(t, a, "configured"); got != 0 {
		t.Fatalf("configured headroom on an old host = %d, want 0", got)
	}
	if got := headroom(t, a, "legacy"); got == 0 {
		t.Fatal("a legacy tier could not use an old host")
	}
	// THE WAIT IS REPORTED BY THE TIER'S OWN HOSTS: the configured tier waits
	// on the old host; the legacy tier, which the old host serves, does not.
	for _, tc := range []struct {
		tier config.Tier
		want bool
	}{{configured, true}, {legacy, false}} {
		if waits, err := a.WaitsForCacheAwareHost(t.Context(), tc.tier); err != nil || waits != tc.want {
			t.Fatalf("tier %s waits = %v, %v; want %v", tc.tier.Label, waits, err, tc.want)
		}
	}

	current := testRegistration("new-host", config.ProviderFirecracker)
	current.WireMin, current.WireVersion, current.WireMax = 12, CacheAuthorityWireVersion,
		CacheAuthorityWireVersion
	if _, err := a.RegisterNode(t.Context(), current); err != nil {
		t.Fatalf("RegisterNode(new): %v", err)
	}
	if waits, err := a.WaitsForCacheAwareHost(t.Context(), configured); err != nil || waits {
		t.Fatalf("with a host on the version, the configured tier waits = %v, %v", waits, err)
	}
	leases, err := a.Escrow(t.Context(), "configured", 1)
	if err != nil || len(leases) != 1 {
		t.Fatalf("Escrow = %v, %v", leases, err)
	}
	if leases[0].TargetNode != "new-host" {
		t.Fatalf("configured lease placed on %q, want new-host", leases[0].TargetNode)
	}
}

// A REF-SCOPED TIER IS PLACED ONLY ON A HOST AT ITS WIRE (#1720), never one between the
// cache authority's and it, which the plane would refuse to send it to; and it waits,
// saying so, while that is every host it has.
func TestARefScopedTierIsPlacedOnlyAtItsWire(t *testing.T) {
	t.Parallel()

	scoped := tier("scoped", 2, 4*config.GiB)
	scoped.Trust = config.WorkloadUntrusted
	scoped.CacheScope = &config.CacheScope{Owner: "acme", Repository: "api"}
	scoped.Cache = &config.TierCache{Publish: config.CachePublishRefScoped}

	a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, []config.Tier{scoped})

	below := testRegistration("below-host", config.ProviderFirecracker)
	below.WireMin, below.WireVersion, below.WireMax = 12, RefScopedCachesWireVersion-1, RefScopedCachesWireVersion-1
	if _, err := a.RegisterNode(t.Context(), below); err != nil {
		t.Fatalf("RegisterNode(below): %v", err)
	}

	if got := headroom(t, a, "scoped"); got != 0 {
		t.Fatalf("ref-scoped headroom on a host one wire below = %d, want 0", got)
	}

	if waits, err := a.WaitsForCacheAwareHost(t.Context(), scoped); err != nil || !waits {
		t.Fatalf("on a host one wire below, the tier waits = %v, %v; want it waiting", waits, err)
	}

	at := testRegistration("at-host", config.ProviderFirecracker)
	at.WireMin, at.WireVersion, at.WireMax = 12, RefScopedCachesWireVersion, RefScopedCachesWireVersion
	if _, err := a.RegisterNode(t.Context(), at); err != nil {
		t.Fatalf("RegisterNode(at): %v", err)
	}

	if waits, err := a.WaitsForCacheAwareHost(t.Context(), scoped); err != nil || waits {
		t.Fatalf("with a host at the wire, the tier waits = %v, %v", waits, err)
	}

	leases, err := a.Escrow(t.Context(), "scoped", 1)
	if err != nil || len(leases) != 1 || leases[0].TargetNode != "at-host" {
		t.Fatalf("Escrow = %+v, %v; want one lease on at-host", leases, err)
	}
}

// A HOST TOO SMALL FOR ONE RUNNER DOES NOT END THE WAIT: a tier whose only
// host on the version cannot hold it is still waiting for one that can.
func TestAnUndersizedCurrentHostDoesNotEndTheWait(t *testing.T) {
	t.Parallel()

	configured := tier("configured", 32, 64*config.GiB)
	off := false
	configured.Cache = &config.TierCache{StickyDisks: &config.CacheToggle{Enabled: &off}}
	a := newBareAllocator(t, Limits{MaxVCPU: 1024, MaxMemory: 2048 * config.GiB}, []config.Tier{configured})

	old := testRegistration("old-host", config.ProviderFirecracker)
	old.WireMin, old.WireVersion, old.WireMax = 12, CacheAuthorityWireVersion-1, CacheAuthorityWireVersion-1
	small := testRegistration("small-host", config.ProviderFirecracker)
	small.VCPU, small.Memory = 4, 8*config.GiB
	for _, reg := range []NodeRegistration{old, small} {
		if _, err := a.RegisterNode(t.Context(), reg); err != nil {
			t.Fatalf("RegisterNode(%s): %v", reg.Name, err)
		}
	}
	if waits, err := a.WaitsForCacheAwareHost(t.Context(), configured); err != nil || !waits {
		t.Fatalf("with only an undersized host on the version, waits = %v, %v; want true", waits, err)
	}
}

// NOR DOES A REMOTE NODE WHOSE SHAPE FITS BUT WHOSE BUDGET DOES NOT: placement
// charges a remote node's contributed budget as it charges a host's.
func TestAnUndersizedRemoteNodeDoesNotEndTheWait(t *testing.T) {
	t.Parallel()

	configured := tier("configured", 32, 64*config.GiB)
	configured.Provider, configured.Providers = "", []config.ProviderKind{config.ProviderFirecracker,
		config.ProviderEC2}
	off := false
	configured.Cache = &config.TierCache{StickyDisks: &config.CacheToggle{Enabled: &off}}
	a := newBareAllocator(t, Limits{MaxVCPU: 1024, MaxMemory: 2048 * config.GiB}, []config.Tier{configured})

	old := testRegistration("old-host", config.ProviderFirecracker)
	old.WireMin, old.WireVersion, old.WireMax = 12, CacheAuthorityWireVersion-1, CacheAuthorityWireVersion-1
	remote := testRegistration("small-ec2", config.ProviderEC2)
	remote.VCPU, remote.Memory = 4, 8*config.GiB
	for _, reg := range []NodeRegistration{old, remote} {
		if _, err := a.RegisterNode(t.Context(), reg); err != nil {
			t.Fatalf("RegisterNode(%s): %v", reg.Name, err)
		}
	}
	if waits, err := a.WaitsForCacheAwareHost(t.Context(), configured); err != nil || !waits {
		t.Fatalf("with only an undersized remote node on the version, waits = %v, %v; want true", waits, err)
	}
}
