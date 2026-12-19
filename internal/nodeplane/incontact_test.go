package nodeplane

import (
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// A NODE IS IN CONTACT WHILE THE PLANE HEARS FROM IT (#2256): registered, it is in contact at its
// registration; silent past the plane's window, it is not, though nothing expired it; a node the
// plane never held is not.
func TestANodeIsInContactWhileThePlaneHearsFromIt(t *testing.T) {
	t.Parallel()

	clock := newTestClock()
	ledger := newLedger()
	p := testPlane(t, WithClock(clock.now), WithRegistrar(ledger))

	if _, ok := p.InContact("never-seen"); ok {
		t.Error("a node the plane never held reads in contact")
	}

	register(t, p, "host", config.ProviderDocker)

	target, held := p.WorkspaceTargetOf("host")
	if !held {
		t.Fatal("a registered node is not a target")
	}

	if epoch, ok := p.InContact("host"); !ok || epoch != target.LedgerEpoch || epoch != ledger.currentEpoch() || epoch == 0 {
		t.Errorf("a node just registered reads epoch %d in contact %t, want the ledger's %d in contact", epoch, ok,
			ledger.currentEpoch())
	}

	// REGISTERED AGAIN, IT IS IN CONTACT AT ITS NEW REGISTRATION.
	register(t, p, "host", config.ProviderDocker)

	if epoch, ok := p.InContact("host"); !ok || epoch != ledger.currentEpoch() || epoch == target.LedgerEpoch {
		t.Errorf("a node registered again reads epoch %d in contact %t, want the ledger's new %d", epoch, ok,
			ledger.currentEpoch())
	}

	// A REGISTRATION IN FLIGHT IS NOT CONTACT: its node is the one being replaced.
	p.mu.Lock()
	p.registering["host"]++
	p.mu.Unlock()

	if _, ok := p.InContact("host"); ok {
		t.Error("a node registering again reads in contact")
	}

	p.mu.Lock()
	p.registering["host"]--
	delete(p.registering, "host")
	p.mu.Unlock()

	clock.advancePastSilence()

	if _, ok := p.InContact("host"); ok {
		t.Error("a node silent past the plane's window reads in contact")
	}
}
