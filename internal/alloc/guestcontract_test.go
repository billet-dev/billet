package alloc

import (
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// A NODE'S GUEST CONTRACT IS WHAT ITS LAST REGISTRATION SAID (#1555): recorded, overwritten by
// the next, and cleared by one that says none, so a node downgraded to a build that does not
// say it reads as not said, never as the contract it spoke before; a value that is not a
// small positive number is recorded as not said; and a decommissioned node is listed as such.
func TestANodesGuestContractIsWhatItsLastRegistrationSaid(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, nil)

	contractOf := func(name string) (NodeGuestContract, bool) {
		t.Helper()

		nodes, err := a.NodeGuestContracts(t.Context())
		if err != nil {
			t.Fatalf("NodeGuestContracts: %v", err)
		}
		for _, n := range nodes {
			if n.Name == name {
				return n, true
			}
		}

		return NodeGuestContract{}, false
	}

	for _, step := range []struct{ said, want string }{
		{"10", "10"},
		{"11", "11"},
		// THE DOWNGRADE: a build that says none clears what the newer one said.
		{"", ""},
		{"12", "12"},
		{"0", ""},
		{"007", "7"},
		{"1234567", ""},
		{"ten", ""},
		{" 9 ", "9"},
	} {
		if _, err := a.RegisterNode(t.Context(), NodeRegistration{
			Name: "fc1", Provider: config.ProviderFirecracker, VCPU: 2, Memory: 8 * config.GiB,
			GuestContract: step.said,
		}); err != nil {
			t.Fatalf("RegisterNode saying %q: %v", step.said, err)
		}

		got, ok := contractOf("fc1")
		if !ok || got.Contract != step.want || got.Provider != config.ProviderFirecracker || got.Decommissioned {
			t.Fatalf("after a registration saying %q the ledger holds %+v (listed %t), want contract %q",
				step.said, got, ok, step.want)
		}
	}

	// A DECOMMISSIONED NODE IS LISTED AS ONE, with the contract it last said.
	if _, err := a.RegisterNode(t.Context(), NodeRegistration{
		Name: "gone", Provider: config.ProviderFirecracker, VCPU: 2, Memory: 8 * config.GiB, GuestContract: "3",
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}
	if _, err := a.Decommission(t.Context(), DecommissionRequest{Node: "gone", Actor: "ops", Force: true}); err != nil {
		t.Fatalf("Decommission: %v", err)
	}
	if got, ok := contractOf("gone"); !ok || !got.Decommissioned || got.Contract != "3" {
		t.Fatalf("a decommissioned node is listed %+v (listed %t), want it decommissioned with contract 3", got, ok)
	}
	if got, _ := contractOf("fc1"); got.Decommissioned {
		t.Fatalf("a node nobody decommissioned is listed %+v", got)
	}
}
