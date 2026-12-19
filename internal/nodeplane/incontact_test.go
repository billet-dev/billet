package nodeplane

import (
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

// A CLAIM IS STAMPED FOR THE PROCESS AND REGISTRATION THAT REPORTED IT ALONE (#2256): one whose
// write the ledger kept after another process registered under the name, or after the name's
// registration moved, stamps nothing.
func TestAClaimIsStampedForItsReporterAlone(t *testing.T) {
	t.Parallel()

	clock := newTestClock()
	p := testPlane(t, WithClock(clock.now), WithRegistrar(newLedger()))

	register(t, p, "host", config.ProviderDocker)

	p.mu.Lock()
	n := p.nodes["host"]
	n.incarnation = "process-a"
	epoch := n.ledgerEpoch
	p.mu.Unlock()

	stamped := func() bool {
		c, _ := p.ContactOf("host")

		return !c.ClaimAt.IsZero()
	}

	p.claimKept("host", "process-b", epoch, true)
	p.claimKept("host", "process-a", epoch+1, true)
	p.claimKept("other", "process-a", epoch, true)

	if stamped() {
		t.Fatal("a claim another process, or another registration, reported was stamped as this one's")
	}

	p.claimKept("host", "process-a", epoch, true)

	if !stamped() {
		t.Fatal("a claim its own process and registration reported was not stamped")
	}

	// ANOTHER'S REPORT BEGUN FORGETS NOTHING; ITS OWN DOES.
	p.claimKept("host", "process-b", epoch, false)

	if !stamped() {
		t.Fatal("another process's report forgot this one's stamp")
	}

	p.claimKept("host", "process-a", epoch, false)

	if stamped() {
		t.Fatal("a newer report of the same process did not forget the last one's stamp")
	}
}
