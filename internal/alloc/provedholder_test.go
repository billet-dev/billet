package alloc

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// A PROVED HOLDER IS KEPT WITH ITS HASH, AND A NODE'S OPEN PROVED LEASES ARE LISTED (#2345): the record
// a restarted plane restores a fence from, on either engine. A lease no proved claim moved is not
// listed, nor another node's, nor one that ended; a record with no hash is listed with none. A record is
// written only over the one its writer read, so a slower write never undoes a move made since.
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

	hash := strings.Repeat("4b", 32)
	other := strings.Repeat("7c", 32)

	for id, now := range map[string]ProvedHolding{
		moved.ID: {Holder: "second", CustodyHash: hash}, hashless.ID: {Holder: "third"},
	} {
		if wrote, err := a.RecordProvedHolder(t.Context(), id, ProvedHolding{}, now); err != nil || !wrote {
			t.Fatalf("RecordProvedHolder %s: %v %v", id, wrote, err)
		}
	}

	// A WRITE OVER A RECORD NO LONGER THERE WRITES NOTHING, whichever half of it changed since.
	for _, stale := range []ProvedHolding{{}, {Holder: "second"}, {CustodyHash: hash}, {Holder: "second", CustodyHash: other}} {
		if wrote, err := a.RecordProvedHolder(t.Context(), moved.ID, stale,
			ProvedHolding{Holder: "fourth", CustodyHash: other}); err != nil || wrote {
			t.Fatalf("a write over the stale read %+v answered %v %v, want nothing written", stale, wrote, err)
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
	elsewhere := "test-host-docker"
	if node == elsewhere {
		elsewhere = "test-host-tart"
	}

	if got, err := a.ProvedLeases(t.Context(), elsewhere); err != nil || len(got) != 0 {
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

// A PROCESS'S CUSTODY HASH IS KEPT AS ITS REGISTRATION FIRST SAID IT, AND A NODE KEEPS ITS NEWEST 64 AND
// ITS OPEN LEASES' PROVED HOLDERS' (#2345): nothing said later for a process replaces its hash, and an old
// process stays kept while a lease is fenced to it.
func TestACustodyHashIsKeptAsFirstSaidAndPruned(t *testing.T) {
	// EACH WRITE A SECOND LATER, so which are newest is the order of registration, never a tie.
	var ticks int64

	clock := func() time.Time {
		ticks++

		return time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC).Add(time.Duration(ticks) * time.Second)
	}

	tiers := []config.Tier{tier("linux", 1, config.GiB)}
	a := newAllocator(t, Limits{MaxVCPU: 4, MaxMemory: 4 * config.GiB}, tiers, WithClock(clock))

	l := reserve(t, a, tiers[0].Label)
	if err := a.Bind(t.Context(), l.ID, l.Epoch, l.TargetNode); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	node := l.TargetNode
	hashOf := func(i int) string { return fmt.Sprintf("%064x", i+1) }

	// ANOTHER NODE'S, recorded first, which no prune of this node's touches.
	if err := a.RecordCustodyHash(t.Context(), "another-node", "q0", hashOf(500)); err != nil {
		t.Fatalf("RecordCustodyHash q0: %v", err)
	}

	if err := a.RecordCustodyHash(t.Context(), node, "p0", hashOf(0)); err != nil {
		t.Fatalf("RecordCustodyHash p0: %v", err)
	}

	if err := a.RecordCustodyHash(t.Context(), node, "p0", hashOf(999)); err != nil {
		t.Fatalf("RecordCustodyHash p0 again: %v", err)
	}

	if kept, err := a.CustodyHashOf(t.Context(), node, "p0"); err != nil || kept != hashOf(0) {
		t.Fatalf("p0's hash reads %q (%v), want the first said", kept, err)
	}

	if kept, err := a.CustodyHashOf(t.Context(), "another-node", "p0"); err != nil || kept != "" {
		t.Fatalf("another node's p0 reads %q (%v), want none", kept, err)
	}

	// p1 HOLDS A LEASE ON A PROVED CLAIM, and is kept past the newest 64.
	if err := a.RecordCustodyHash(t.Context(), node, "p1", hashOf(1)); err != nil {
		t.Fatalf("RecordCustodyHash p1: %v", err)
	}

	if wrote, err := a.RecordProvedHolder(t.Context(), l.ID, ProvedHolding{},
		ProvedHolding{Holder: "p1", CustodyHash: hashOf(1)}); err != nil || !wrote {
		t.Fatalf("RecordProvedHolder: %v %v", wrote, err)
	}

	for i := 2; i < 2+64; i++ {
		if err := a.RecordCustodyHash(t.Context(), node, fmt.Sprintf("p%d", i), hashOf(i)); err != nil {
			t.Fatalf("RecordCustodyHash p%d: %v", i, err)
		}
	}

	for incarnation, want := range map[string]string{"p0": "", "p1": hashOf(1), "p2": hashOf(2), "p65": hashOf(65)} {
		if kept, err := a.CustodyHashOf(t.Context(), node, incarnation); err != nil || kept != want {
			t.Errorf("%s's hash reads %q (%v), want %q", incarnation, kept, err, want)
		}
	}

	// ONCE ITS LEASE ENDS, the proved holder is pruned at the next registration.
	if err := a.Release(t.Context(), l.ID, l.Epoch, PhaseFailed); err != nil {
		t.Fatalf("Release: %v", err)
	}

	if err := a.RecordCustodyHash(t.Context(), node, "p66", hashOf(66)); err != nil {
		t.Fatalf("RecordCustodyHash p66: %v", err)
	}

	for incarnation, want := range map[string]string{"p1": "", "p2": "", "p3": hashOf(3), "p66": hashOf(66)} {
		if kept, err := a.CustodyHashOf(t.Context(), node, incarnation); err != nil || kept != want {
			t.Errorf("after the release, %s's hash reads %q (%v), want %q", incarnation, kept, err, want)
		}
	}

	if kept, err := a.CustodyHashOf(t.Context(), "another-node", "q0"); err != nil || kept != hashOf(500) {
		t.Errorf("another node's q0 reads %q (%v) after this node's prunes, want it kept", kept, err)
	}
}
