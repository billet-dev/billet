package alloc

import (
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// A PROVED HOLDER IS KEPT WITH ITS HASH, AND A NODE'S OPEN PROVED LEASES ARE LISTED (#2345): the record
// a restarted plane restores a fence from, on either engine. A lease no proved claim moved is not
// listed, nor another node's, nor one that ended; a record with no hash is listed with none.
func TestAProvedHolderIsKeptWithItsHashAndListed(t *testing.T) {
	tiers := []config.Tier{tier("linux", 1, config.GiB)}
	a := newAllocator(t, Limits{MaxVCPU: 4, MaxMemory: 4 * config.GiB}, tiers)

	bound := func(request int64) *Lease {
		t.Helper()

		l := reserve(t, a, tiers[0].Label)
		if err := a.Assign(t.Context(), l.ID, l.Epoch, 1, request); err != nil {
			t.Fatalf("Assign: %v", err)
		}

		if err := a.Bind(t.Context(), l.ID, l.Epoch, l.TargetNode); err != nil {
			t.Fatalf("Bind: %v", err)
		}

		return l
	}

	moved := bound(41)
	hashless := bound(42)
	unmoved := bound(43)
	node := moved.TargetNode

	if hashless.TargetNode != node || unmoved.TargetNode != node {
		t.Fatalf("the leases were placed on %q, %q and %q; the test needs them on one node", node,
			hashless.TargetNode, unmoved.TargetNode)
	}

	const hash = "4bf5122f344554c53bde2ebb8cd2b7e3d1600ad631c385a5d7cce23c7785459a"

	for id, record := range map[string][2]string{
		moved.ID: {"second", hash}, hashless.ID: {"third", ""},
	} {
		if err := a.RecordProvedHolder(t.Context(), id, record[0], record[1]); err != nil {
			t.Fatalf("RecordProvedHolder %s: %v", id, err)
		}
	}

	launch, err := a.LeaseLaunch(t.Context(), moved.ID)
	if err != nil || launch.ProvedHolder != "second" || launch.ProvedCustodyHash != hash {
		t.Fatalf("the moved lease's launch reads %+v (%v), want its proved holder and hash", launch, err)
	}

	if launch, err := a.LeaseLaunch(t.Context(), unmoved.ID); err != nil || launch.ProvedHolder != "" ||
		launch.ProvedCustodyHash != "" {
		t.Fatalf("an unmoved lease's launch reads %+v (%v), want no proved holder", launch, err)
	}

	// ANOTHER NODE LISTS NONE OF THEM.
	other := "test-host-docker"
	if node == other {
		other = "test-host-tart"
	}

	if got, err := a.ProvedLeases(t.Context(), other); err != nil || len(got) != 0 {
		t.Fatalf("another node's proved leases are %+v (%v), want none", got, err)
	}

	got, err := a.ProvedLeases(t.Context(), node)
	if err != nil {
		t.Fatalf("ProvedLeases: %v", err)
	}

	want := map[string]ProvedLease{
		moved.ID:    {ID: moved.ID, RequestID: 41, Holder: "second", CustodyHash: hash},
		hashless.ID: {ID: hashless.ID, RequestID: 42, Holder: "third"},
	}

	if len(got) != len(want) {
		t.Fatalf("the node's proved leases are %+v, want %+v", got, want)
	}

	for _, l := range got {
		if want[l.ID] != l {
			t.Errorf("listed %+v, want %+v", l, want[l.ID])
		}
	}

	// A LEASE THAT ENDED IS NOT LISTED: it has nothing to fence.
	if err := a.Release(t.Context(), moved.ID, moved.Epoch, PhaseFailed); err != nil {
		t.Fatalf("Release: %v", err)
	}

	got, err = a.ProvedLeases(t.Context(), node)
	if err != nil || len(got) != 1 || got[0].ID != hashless.ID {
		t.Fatalf("after the release the node's proved leases are %+v (%v), want only the hashless one", got, err)
	}
}
