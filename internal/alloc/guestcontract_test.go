package alloc

import (
	"database/sql"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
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
	if got, ok := contractOf("gone"); !ok || !got.Decommissioned || got.DecommissionProven || got.Contract != "3" {
		t.Fatalf("a node decommissioned by force is listed %+v (listed %t), want it decommissioned unproven with "+
			"contract 3", got, ok)
	}
	if got, _ := contractOf("fc1"); got.Decommissioned || !got.Live {
		t.Fatalf("a live node nobody decommissioned is listed %+v", got)
	}
}

// AND A NODE DECOMMISSIONED ON PROOF IS LISTED AS PROVEN (#1555): the reap says it gone rather than
// asking it, and a reader that never read the proof would make every decommission unproven.
func TestANodeDecommissionedOnProofIsListedProven(t *testing.T) {
	t.Parallel()

	a, clock := barrierAllocator(t)
	barrier := requestBarrier(t, a)

	establishProof(t, a, clock, barrier)

	if err := a.NodeGone(t.Context(), "host-a", fenceOf(t, a, "host-a").Epoch); err != nil {
		t.Fatalf("NodeGone: %v", err)
	}

	if proven, err := a.Decommission(t.Context(), DecommissionRequest{Node: "host-a", Actor: "ops"}); err != nil ||
		!proven {
		t.Fatalf("Decommission = %t, %v; want a proven decommission", proven, err)
	}

	nodes, err := a.NodeGuestContracts(t.Context())
	if err != nil {
		t.Fatalf("NodeGuestContracts: %v", err)
	}

	for _, n := range nodes {
		if n.Name == "host-a" {
			if !n.Decommissioned || !n.DecommissionProven || n.Live || n.Released {
				t.Fatalf("a node decommissioned on proof is listed %+v, want decommissioned, proven, not live and "+
					"not released: a person's decommission rejoins on its next registration", n)
			}

			return
		}
	}

	t.Fatalf("host-a is not listed among %+v", nodes)
}

// A POOL HOST ITS SOURCE RELEASED IS LISTED RELEASED (#1555), the one decommission the reap reads as
// gone, since its certificates were revoked before the release was sealed.
func TestAPoolHostItsSourceReleasedIsListedReleased(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, nil)

	if _, err := a.RegisterNode(t.Context(), NodeRegistration{
		Name: "pooled", Provider: config.ProviderFirecracker, VCPU: 2, Memory: 8 * config.GiB, GuestContract: "9",
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		return retireReleasedNodeTx(t.Context(), state.WriteQueries(tx), "pooled", time.Now())
	}); err != nil {
		t.Fatalf("retire the released node: %v", err)
	}

	nodes, err := a.NodeGuestContracts(t.Context())
	if err != nil {
		t.Fatalf("NodeGuestContracts: %v", err)
	}

	for _, n := range nodes {
		switch {
		case n.Name == "pooled" && (!n.Released || !n.Decommissioned || n.Contract != "9"):
			t.Fatalf("a pool host its source released is listed %+v, want it released with its contract", n)
		case n.Name != "pooled" && n.Released:
			t.Fatalf("a host nobody released is listed released: %+v", n)
		case n.Name == "pooled":
			return
		}
	}

	t.Fatalf("pooled is not listed among %+v", nodes)
}
