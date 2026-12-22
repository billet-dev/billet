package alloc

import (
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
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
	if got, ok := contractOf("gone"); !ok || !got.Decommissioned || got.Released || got.Contract != "3" {
		t.Fatalf("a node decommissioned by force is listed %+v (listed %t), want it decommissioned, not released, with "+
			"contract 3", got, ok)
	}
	if got, _ := contractOf("fc1"); got.Decommissioned || !got.Live {
		t.Fatalf("a live node nobody decommissioned is listed %+v", got)
	}
}

// AND A NODE DECOMMISSIONED ON PROOF IS LISTED DECOMMISSIONED AND NOT RELEASED (#1555): a person's
// decommission revokes nothing, so the host rejoins on its next registration, and the reap
// reads it as could-not-tell.
func TestANodeDecommissionedOnProofIsListedUnreleased(t *testing.T) {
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
			if !n.Decommissioned || n.Live || n.Released {
				t.Fatalf("a node decommissioned on proof is listed %+v, want decommissioned, not live and "+
					"not released: a person's decommission rejoins on its next registration", n)
			}

			return
		}
	}

	t.Fatalf("host-a is not listed among %+v", nodes)
}

// A POOL HOST IS LISTED RELEASED FROM ITS SEAL TO ITS END (#1555), the one host the reap reads as
// gone: from the seal, which revokes its certificates first, through its source's release and
// its being gone, every registration under it is refused, whatever its decommission record
// says since (a close hands the record to another actor). A host whose release is only asked
// for is not, since it still registers, and no other node ever is. At every step each node's
// listing agrees with PoolHostReleased, which registration asks, so the two copies of the
// predicate cannot drift apart.
func TestAPoolHostIsListedReleasedFromItsSealToItsEnd(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	a := poolAllocator(t, &now)
	ctx := t.Context()
	node := joinedPoolNode(t, a)

	// A NODE NO POOL ORDER NAMES, beside the pool host: a listing whose predicate lost its
	// tie to the node would read it released once any order is sealed.
	if _, err := a.RegisterNode(ctx, NodeRegistration{
		Name: "fc1", Provider: config.ProviderFirecracker, VCPU: 2, Memory: 8 * config.GiB, GuestContract: "9",
	}); err != nil {
		t.Fatalf("RegisterNode(fc1): %v", err)
	}

	released := func(when string) bool {
		t.Helper()

		nodes, err := a.NodeGuestContracts(ctx)
		if err != nil {
			t.Fatalf("%s: NodeGuestContracts: %v", when, err)
		}

		found := false
		for _, n := range nodes {
			var asked bool
			if err := a.db.View(ctx, func(q querier) error {
				var err error
				asked, err = state.ReadQueries(q).PoolHostReleased(ctx, n.Name)

				return err
			}); err != nil {
				t.Fatalf("%s: PoolHostReleased(%s): %v", when, n.Name, err)
			}

			switch {
			case n.Released != asked:
				t.Fatalf("%s: %s is listed released %t, but registration asks %t", when, n.Name, n.Released, asked)
			case n.Name == "fc1" && n.Released:
				t.Fatalf("%s: a node no pool order names is listed released", when)
			case n.Name == node:
				found = true
			}
		}

		if !found {
			t.Fatalf("%s: %s is not listed among %+v", when, node, nodes)
		}

		for _, n := range nodes {
			if n.Name == node {
				return n.Released
			}
		}

		return false
	}

	if released("joined") {
		t.Fatal("a joined pool host is listed released")
	}

	now = now.Add(time.Second)
	if _, err := a.RequestPoolRelease(ctx, "pa", "the pool shrinks"); err != nil {
		t.Fatalf("RequestPoolRelease: %v", err)
	}
	if released("its release asked for") {
		t.Fatal("a pool host whose release is only asked for is listed released, though it still registers")
	}

	now = now.Add(time.Hour)
	if _, err := a.Reconcile(ctx, node, nil, a.InventoryMark()); err != nil {
		t.Fatal(err)
	}
	decommissionOnProof(t, a, &now, requestBarrier(t, a), node)

	if _, err := a.SealPoolRelease(ctx, "pa"); err != nil {
		t.Fatalf("SealPoolRelease: %v", err)
	}
	if !released("sealed") {
		t.Fatal("a sealed pool host is not listed released")
	}

	if err := a.PoolOrderReleased(ctx, "pa"); err != nil {
		t.Fatal(err)
	}
	if !released("released") {
		t.Fatal("a released pool host is not listed released")
	}

	if err := a.PoolOrderGone(ctx, "pa"); err != nil {
		t.Fatal(err)
	}
	if !released("gone") {
		t.Fatal("a pool host whose source said it is gone is not listed released, after its close handed its " +
			"decommission record to another actor")
	}

	// AND ITS REGISTRATION IS REFUSED, which is what makes it gone; the node beside it, which no
	// order names, still registers.
	if _, err := a.RegisterNode(ctx, NodeRegistration{
		Name: node, Provider: config.ProviderFirecracker, VCPU: 2, Memory: 8 * config.GiB,
	}); !errors.Is(err, ErrPoolHostReleased) {
		t.Fatalf("a registration after the host is gone answered %v, want ErrPoolHostReleased", err)
	}
	if _, err := a.RegisterNode(ctx, NodeRegistration{
		Name: "fc1", Provider: config.ProviderFirecracker, VCPU: 2, Memory: 8 * config.GiB, GuestContract: "9",
	}); err != nil {
		t.Fatalf("a node no order names could not register again: %v", err)
	}
}
