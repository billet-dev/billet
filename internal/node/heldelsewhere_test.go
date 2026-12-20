package node

import (
	"fmt"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
)

// A SWEEP LEAVES A QUARANTINED LEASE ANOTHER PROCESS OF ITS NODE HOLDS (#2340): the take of its
// runner is answered held elsewhere, and adopting it is then nothing to fail on every sweep; the
// instance stays, nothing is adopted, and nothing is destroyed.
func TestASweepLeavesAQuarantinedLeaseHeldElsewhere(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if err := a.ExpireForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}

	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}

	current := New(a, host, &fakeJIT{setID: 7,
		recoverErr: fmt.Errorf("%w: lease %s", dispatch.ErrHeldElsewhere, lease.ID)}, p, nil)

	instances, err := p.List(t.Context())
	if err != nil || len(instances) != 1 {
		t.Fatalf("the host lists %d instances (%v), want the job's", len(instances), err)
	}

	if err := current.adoptQuarantined(t.Context(), lease.ID, instances[0]); err != nil {
		t.Fatalf("adoptQuarantined = %v, want a lease held elsewhere left alone", err)
	}

	if err := current.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if held := current.heldLeases(); len(held) != 0 {
		t.Errorf("the sweep adopted %v, want nothing", held)
	}

	if len(p.live) != 1 || len(p.destroyAttempts) != 0 {
		t.Errorf("the sweep changed the compute: live %v, destroy attempts %v", p.live, p.destroyAttempts)
	}

	l, err := a.Lease(t.Context(), lease.ID)
	if err != nil || l.Phase != alloc.PhaseQuarantine {
		t.Errorf("the lease is %+v (%v), want it still quarantined and charged", l, err)
	}
}

// RECOVERY LEAVES A STOPPED INSTANCE ANOTHER PROCESS OF ITS NODE HOLDS (#2340): its lease is open,
// and a renewal answered held elsewhere says it is that process's, so nothing is destroyed.
func TestRecoveryLeavesAStoppedInstanceHeldElsewhere(t *testing.T) {
	h := newHandoverHost(t)

	first, _ := h.process(t)
	h.launch(t, first)
	h.p.stop(h.name)

	h.rec.heldElsewhere.Store(true)

	current, _ := h.process(t)
	if err := current.Recover(t.Context()); err != nil {
		t.Fatalf("Recover = %v, want a stopped instance held elsewhere left alone", err)
	}

	if len(h.p.destroyAttempts) != 0 {
		t.Errorf("recovery destroyed %v, want nothing", h.p.destroyAttempts)
	}

	if held := current.heldLeases(); len(held) != 0 {
		t.Errorf("recovery adopted %v, want nothing", held)
	}
}
