package nodeplane

import (
	"context"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/upgradeclaim"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// THE PLANE'S WORD ON A NODE (#2256): registered, it is in contact at its registration, its
// inventory unknown until its process supplies one; a whole inventory naming nothing runs
// nothing, one naming an instance does not; registered again, it is at its new registration;
// registering, or silent past the plane's window though nothing expired it, it is not in contact;
// and a node the plane never held is not held.
func TestThePlanesWordOnANode(t *testing.T) {
	t.Parallel()

	clock := newTestClock()
	ledger := newLedger()
	p := testPlane(t, WithClock(clock.now), WithRegistrar(ledger))

	if _, held := p.ContactOf("never-seen"); held {
		t.Error("a node the plane never held reads held")
	}

	register(t, p, "host", config.ProviderDocker)

	first, held := p.ContactOf("host")
	if !held || !first.InContact || first.Epoch != ledger.currentEpoch() || first.Epoch == 0 || !first.Alone {
		t.Fatalf("a node just registered reads %+v (held %t), want in contact at the ledger's %d", first, held,
			ledger.currentEpoch())
	}

	if first.RunsNothing {
		t.Error("a node that supplied no inventory reads as running nothing")
	}

	setInventory := func(known bool, names ...string) {
		p.mu.Lock()
		defer p.mu.Unlock()

		n := p.nodes["host"]
		n.inventoryKnown, n.inventory = known, map[string]bool{}

		for _, name := range names {
			n.inventory[name] = true
		}
	}

	setInventory(true)

	if c, _ := p.ContactOf("host"); !c.RunsNothing {
		t.Error("a node whose whole inventory names nothing does not read as running nothing")
	}

	setInventory(true, "microvm-1")

	if c, _ := p.ContactOf("host"); c.RunsNothing {
		t.Error("a node whose inventory names an instance reads as running nothing")
	}

	register(t, p, "host", config.ProviderDocker)

	if c, _ := p.ContactOf("host"); !c.InContact || c.Epoch != ledger.currentEpoch() || c.Epoch == first.Epoch {
		t.Errorf("a node registered again reads %+v, want in contact at the ledger's new %d", c, ledger.currentEpoch())
	}

	// ANOTHER NODE REGISTERING, OR HELD, AND THIS ONE IS NOT ALONE.
	p.mu.Lock()
	p.registering["other"]++
	p.mu.Unlock()

	if c, _ := p.ContactOf("host"); c.Alone || !c.InContact {
		t.Errorf("beside another node registering: %+v, want in contact and not alone", c)
	}

	p.mu.Lock()
	delete(p.registering, "other")
	p.mu.Unlock()

	register(t, p, "other", config.ProviderDocker)

	if c, _ := p.ContactOf("host"); c.Alone {
		t.Errorf("beside another node held: %+v, want not alone", c)
	}

	// A REGISTRATION IN FLIGHT IS NOT CONTACT: its node is the one being replaced.
	p.mu.Lock()
	p.registering["host"]++
	p.mu.Unlock()

	if c, _ := p.ContactOf("host"); c.InContact {
		t.Error("a node registering again reads in contact")
	}

	p.mu.Lock()
	delete(p.registering, "host")
	p.mu.Unlock()

	clock.advancePastSilence()

	if c, _ := p.ContactOf("host"); c.InContact {
		t.Error("a node silent past the plane's window reads in contact")
	}
}

// A CLAIM IS STAMPED FOR THE PROCESS, REGISTRATION AND REPORT THAT MADE IT ALONE (#2256): one whose
// write the ledger kept after another process registered under the name, after the name's
// registration moved, or after a newer report was accepted, stamps nothing; the stamp says
// whether its claim was none.
func TestAClaimIsStampedForItsReporterAlone(t *testing.T) {
	t.Parallel()

	clock := newTestClock()
	p := testPlane(t, WithClock(clock.now), WithRegistrar(newLedger()))

	register(t, p, "host", config.ProviderDocker)

	p.mu.Lock()
	n := p.nodes["host"]
	n.incarnation = "process-a"
	n.claimSeq = 2
	epoch := n.ledgerEpoch
	p.mu.Unlock()

	read := func() Contact {
		c, _ := p.ContactOf("host")

		return c
	}

	p.claimKept(t.Context(), "host", "process-b", epoch, 2, clock.now(), true)
	p.claimKept(t.Context(), "host", "process-a", epoch+1, 2, clock.now(), true)
	p.claimKept(t.Context(), "other", "process-a", epoch, 2, clock.now(), true)
	p.claimKept(t.Context(), "host", "process-a", epoch, 1, clock.now(), true)

	if c := read(); !c.ClaimAt.IsZero() {
		t.Fatalf("a claim another process, registration or older report made was stamped: %+v", c)
	}

	p.claimKept(t.Context(), "host", "process-a", epoch, 2, clock.now(), true)

	if c := read(); c.ClaimAt.IsZero() || !c.ClaimNone {
		t.Fatalf("its own newest report's none reads %+v, want stamped none", c)
	}

	p.claimKept(t.Context(), "host", "process-a", epoch, 2, clock.now(), false)

	if c := read(); c.ClaimAt.IsZero() || c.ClaimNone {
		t.Fatalf("its own newest report's held reads %+v, want stamped and not none", c)
	}
}

// A REPORT ENDED BEFORE ITS TURN STILL FORGETS THE LAST STAMP (#2256): accepted from the node's
// present process, it says the last report's claim is no longer the host's, whether or not its
// own write ever starts.
func TestAReportEndedBeforeItsTurnForgetsTheLastStamp(t *testing.T) {
	t.Parallel()

	clock := newTestClock()
	p := testPlane(t, WithClock(clock.now), WithRegistrar(newLedger()))

	register(t, p, "host", config.ProviderDocker)

	p.mu.Lock()
	n := p.nodes["host"]
	n.incarnation, n.wireVersion = "process-a", nodeapi.Version
	p.mu.Unlock()

	if err := p.RecordUpgradeClaim(t.Context(), "host", "process-a", upgradeclaim.Claim{State: upgradeclaim.StateNone}); err != nil {
		t.Fatalf("RecordUpgradeClaim: %v", err)
	}

	if c, _ := p.ContactOf("host"); c.ClaimAt.IsZero() || !c.ClaimNone {
		t.Fatalf("a kept none reads %+v", c)
	}

	ended, cancel := context.WithCancel(t.Context())
	cancel()

	held := upgradeclaim.Claim{State: upgradeclaim.StateHeld, Kind: "host-upgrade", Dir: "/var/lib/billet/upgrades/u",
		Step: "rolled_back"}
	if err := p.RecordUpgradeClaim(ended, "host", "process-a", held); err == nil {
		t.Fatal("a report whose context had ended was kept")
	}

	if c, _ := p.ContactOf("host"); !c.ClaimAt.IsZero() {
		t.Fatalf("after a report that ended before its turn the last none reads kept: %+v", c)
	}
}

// A CLAIM IS STAMPED WITH WHEN ITS REPORT WAS ACCEPTED (#2256), however long its write and the
// plane's lock took after; and one whose request ended before its stamp stamps nothing.
func TestAClaimIsStampedWithItsAcceptance(t *testing.T) {
	t.Parallel()

	clock := newTestClock()
	p := testPlane(t, WithClock(clock.now), WithRegistrar(newLedger()))

	register(t, p, "host", config.ProviderDocker)

	p.mu.Lock()
	n := p.nodes["host"]
	n.incarnation, n.claimSeq = "process-a", 1
	epoch := n.ledgerEpoch
	p.mu.Unlock()

	accepted := clock.now()
	clock.advancePastSilence()

	ended, cancel := context.WithCancel(t.Context())
	cancel()

	p.claimKept(ended, "host", "process-a", epoch, 1, accepted, true)

	if c, _ := p.ContactOf("host"); !c.ClaimAt.IsZero() {
		t.Fatalf("a report whose request ended was stamped: %+v", c)
	}

	p.claimKept(t.Context(), "host", "process-a", epoch, 1, accepted, true)

	if c, _ := p.ContactOf("host"); !c.ClaimAt.Equal(accepted) {
		t.Fatalf("a report kept long after it was accepted reads %s, want its acceptance %s", c.ClaimAt, accepted)
	}
}

// A BUSY PLANE GIVES NO WORD ON A NODE (#2256): an idle stop that waited for its lock would hold
// its cordon as long as the plane's ledger work, so it answers not held, which keeps the host up.
func TestABusyPlaneGivesNoWord(t *testing.T) {
	t.Parallel()

	p := testPlane(t)

	register(t, p, "host", config.ProviderDocker)

	p.mu.Lock()
	_, held := p.ContactOf("host")
	p.mu.Unlock()

	if held {
		t.Fatal("a plane whose lock is held gave its word on a node")
	}

	if _, held := p.ContactOf("host"); !held {
		t.Fatal("a plane whose lock is free gave no word on a node it holds")
	}
}
