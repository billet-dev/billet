package alloc

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// A TIER FILLS THE FIRST SITE IT LISTS BEFORE IT TAKES THE NEXT, AND PACK DECIDES WITHIN
// A SITE (#1541): pack alone would aim the first lease at the host with least room, the
// cloud one; the preference holds it at home until home is full, and the lease records
// which site of the order it took.
func TestATierFillsItsFirstSiteBeforeItsNext(t *testing.T) {
	tr := config.Tier{
		Label: "sited", Provider: config.ProviderDocker, GuestOS: config.GuestLinux,
		VCPU: 4, Memory: 8 * config.GiB, Image: "ubuntu", Sites: []string{"home", "cloud"},
	}

	a := newBareAllocator(t, Limits{MaxVCPU: 1000, MaxMemory: 4000 * config.GiB}, []config.Tier{tr},
		WithPlacement(config.PlacementPack))

	for _, reg := range []NodeRegistration{
		{Name: "home-a", Provider: config.ProviderDocker, Site: "home", VCPU: 16, Memory: 640 * config.GiB},
		{Name: "home-b", Provider: config.ProviderDocker, Site: "home", VCPU: 8, Memory: 640 * config.GiB},
		{Name: "cloud-a", Provider: config.ProviderDocker, Site: "cloud", VCPU: 8, Memory: 640 * config.GiB},
		{Name: "elsewhere", Provider: config.ProviderDocker, Site: "lab", VCPU: 4, Memory: 640 * config.GiB},
	} {
		mustRegister(t, a, reg)
	}

	want := []string{"home-b", "home-b", "home-a", "home-a", "home-a", "home-a", "cloud-a", "cloud-a"}
	for i, node := range want {
		lease, err := a.Reserve(t.Context(), "sited")
		if err != nil {
			t.Fatalf("Reserve %d: %v", i, err)
		}

		if lease.TargetNode != node {
			t.Fatalf("lease %d aimed at %q, want %q (the order %v)", i, lease.TargetNode, node, want)
		}

		rank := 0
		if node == "cloud-a" {
			rank = 1
		}

		if lease.PreferenceRank != rank {
			t.Errorf("lease %d on %s records preference rank %d, want %d", i, node, lease.PreferenceRank, rank)
		}
	}

	// A SITE THE TIER DOES NOT LIST IS NEVER A FALLBACK.
	if lease, err := a.Reserve(t.Context(), "sited"); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("with its listed sites full the tier was granted %+v, %v; want ErrNoCapacity", lease, err)
	}
}

// THE PROVIDER'S PREFERENCE STILL OUTRANKS THE SITE'S: the order is provider first, then
// site within a provider, so a preferred backend at the second site wins over a fallback
// backend at the first.
func TestAProvidersPreferenceOutranksASitesPreference(t *testing.T) {
	tr := config.Tier{
		Label: "sited", Providers: []config.ProviderKind{config.ProviderDocker, config.ProviderFirecracker},
		GuestOS: config.GuestLinux, VCPU: 4, Memory: 8 * config.GiB, Image: "ubuntu",
		Sites: []string{"home", "cloud"},
	}

	a := newBareAllocator(t, Limits{MaxVCPU: 1000, MaxMemory: 4000 * config.GiB}, []config.Tier{tr},
		WithPlacement(config.PlacementPack))

	mustRegister(t, a, NodeRegistration{Name: "fc-home", Provider: config.ProviderFirecracker, Site: "home",
		VCPU: 8, Memory: 640 * config.GiB})
	mustRegister(t, a, NodeRegistration{Name: "docker-cloud", Provider: config.ProviderDocker, Site: "cloud",
		VCPU: 64, Memory: 640 * config.GiB})

	lease, err := a.Reserve(t.Context(), "sited")
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}

	if lease.TargetNode != "docker-cloud" {
		t.Errorf("aimed at %q, want docker-cloud, the preferred provider at the tier's second site", lease.TargetNode)
	}
}
