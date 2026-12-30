package node

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
)

// errTestSuperseded is the node wire's superseded verdict, marked as nodeclient marks it (a
// package this one's tests cannot import, since it imports this one).
type errTestSuperseded struct{}

func (errTestSuperseded) Error() string { return "another process is registered as this node" }
func (errTestSuperseded) Superseded()   {}

// supersededLedger is the allocator as a superseded process meets it over the wire: the
// inventory and the launched and quarantined sets answer what each is set to (superseded, unread,
// or, nil, the ledger's own answer), and a lease answers only where this process may still
// maintain it (mine); any other lease is refused superseded, or, while unread is set, goes
// unanswered.
type supersededLedger struct {
	*alloc.Allocator

	inventory, launched, quarantined error

	mine   map[string]bool
	unread bool

	// claimable are the leases a custody claim moves to this process, as the plane moves a crashed
	// predecessor's on its proved secret (#2332); claimed is what claims named.
	claimable map[string]bool
	claimed   []string
}

// ClaimPredecessors moves to this process what is claimable, as the plane moves what a proof covers.
func (l *supersededLedger) ClaimPredecessors(_ context.Context, leaseIDs []string) ([]string, error) {
	l.claimed = append(l.claimed, leaseIDs...)

	var held []string

	for _, id := range leaseIDs {
		if l.claimable[id] {
			l.mine[id] = true
			held = append(held, id)
		}
	}

	return held, nil
}

func (l *supersededLedger) Reconcile(ctx context.Context, node string, running []string, at time.Time) (int, error) {
	if l.inventory != nil {
		return 0, l.inventory
	}

	return l.Allocator.Reconcile(ctx, node, running, at)
}

func (l *supersededLedger) LaunchedLeaseIDs(ctx context.Context, node string) (map[string]bool, error) {
	if l.launched != nil {
		return nil, l.launched
	}

	return l.Allocator.LaunchedLeaseIDs(ctx, node)
}

func (l *supersededLedger) QuarantinedLeaseIDs(ctx context.Context, node string) (map[string]bool, error) {
	if l.quarantined != nil {
		return nil, l.quarantined
	}

	return l.Allocator.QuarantinedLeaseIDs(ctx, node)
}

func (l *supersededLedger) Lease(ctx context.Context, leaseID string) (*alloc.Lease, error) {
	switch {
	case l.mine[leaseID]:
		return l.Allocator.Lease(ctx, leaseID)
	case l.unread:
		return nil, errUnanswered
	default:
		return nil, errTestSuperseded{}
	}
}

// A RECOVERY THAT LEARNS IT WAS SUPERSEDED KEEPS THAT VERDICT AND RECOVERS WHAT IT MAY (#1169).
//
// Two jobs an earlier process left run here. The plane answers one of this recovery's reads
// superseded, wherever it comes, and lets it read only the lease of the job it may still maintain:
// that job is adopted into custody, the other is left alone, nothing is destroyed, and the
// recovery answers the verdict, so the loop drains rather than registering again. A read that then
// fails for another reason (the launched set, as the issue has it, or a lease) does not take the
// verdict's place.
func TestASupersededRecoveryKeepsTheVerdictAndAdoptsWhatItMayMaintain(t *testing.T) {
	t.Parallel()

	superseded := errTestSuperseded{}

	for _, tc := range []struct {
		name                             string
		inventory, launched, quarantined error
		unread                           bool
	}{
		{name: "every set superseded", inventory: superseded, launched: superseded, quarantined: superseded},
		{name: "every set superseded, the other lease unread", inventory: superseded, launched: superseded,
			quarantined: superseded, unread: true},
		{name: "the quarantined set superseded, the launched set unread", inventory: superseded,
			launched: errUnanswered, quarantined: superseded},
		{name: "superseded between those reads and its report", inventory: superseded},
		{name: "the inventory accepted, the launched set superseded", launched: superseded, quarantined: superseded},
	} {
		unread := tc.unread
		p := &fakeProvider{kind: config.ProviderDocker}
		a, host := newAllocatorWithHost(t)

		earlier := New(a, host, &fakeJIT{setID: 7}, p, nil)
		if err := earlier.Recover(t.Context()); err != nil {
			t.Fatalf("Recover: %v", err)
		}

		var leases []string

		for range 2 {
			lease := assignedLease(t, a)

			assigned, err := a.Lease(t.Context(), lease.ID)
			if err != nil {
				t.Fatalf("read the lease: %v", err)
			}

			if err := earlier.Launch(t.Context(), lease, dockerSpec(),
				Job{RequestID: assigned.RequestID, Event: "push"}); err != nil {
				t.Fatalf("Launch: %v", err)
			}

			leases = append(leases, lease.ID)
		}

		ledger := &supersededLedger{
			Allocator: a, inventory: tc.inventory, launched: tc.launched, quarantined: tc.quarantined,
			mine: map[string]bool{leases[0]: true}, unread: unread,
		}
		r := New(ledger, host, &fakeJIT{setID: 7}, p, nil)

		err := r.Recover(t.Context())
		if !supersededByPlane(err) {
			t.Fatalf("%s: a superseded recovery answered %v, want the superseded verdict", tc.name, err)
		}

		if got := r.CustodyLeases(); !slices.Equal(got, leases[:1]) {
			t.Errorf("%s: the superseded recovery holds %v in custody, want only %v, the lease it may "+
				"maintain", tc.name, got, leases[:1])
		}

		if len(p.destroyed) != 0 {
			t.Errorf("%s: a superseded recovery destroyed %v", tc.name, p.destroyed)
		}
	}
}

// A RECOVERY ANSWERED NOTHING BUT FAILURES IS NO VERDICT: an unread set is could-not-tell, and the
// recovery answers that failure, not supersession (#1169).
func TestARecoveryNeverAnsweredSupersededHasNoVerdict(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)

	earlier := New(a, host, &fakeJIT{setID: 7}, p, nil)
	if err := earlier.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	lease := assignedLease(t, a)

	assigned, err := a.Lease(t.Context(), lease.ID)
	if err != nil {
		t.Fatalf("read the lease: %v", err)
	}

	if err := earlier.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: assigned.RequestID, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	ledger := &answeringLedger{Allocator: a}
	ledger.down.Store(true)

	r := New(ledger, host, &fakeJIT{setID: 7}, p, nil)

	err = r.Recover(t.Context())
	if err == nil || supersededByPlane(err) || !errors.Is(err, errUnanswered) {
		t.Fatalf("a recovery whose plane did not answer answered %v, want that, and no verdict", err)
	}
}

// A SUPERSEDED RECOVERY CLAIMS FIRST WHAT ITS HOST'S EARLIER PROCESSES LEFT (#2332): a lease a
// crashed predecessor was given is no one's this process may read until its claim proves it the
// host's own; claimed, it is adopted, and one the claim does not move stays alone. A job somebody
// paused is claimed as well (#2655).
func TestASupersededRecoveryClaimsWhatACrashedPredecessorLeft(t *testing.T) {
	t.Parallel()

	for _, paused := range []bool{false, true} {
		t.Run(fmt.Sprintf("paused %v", paused), func(t *testing.T) {
			t.Parallel()
			claimsWhatACrashedPredecessorLeft(t, paused)
		})
	}
}

func claimsWhatACrashedPredecessorLeft(t *testing.T, paused bool) {
	t.Helper()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)

	earlier := New(a, host, &fakeJIT{setID: 7}, p, nil)
	if err := earlier.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	var leases []string

	for range 2 {
		lease := assignedLease(t, a)

		assigned, err := a.Lease(t.Context(), lease.ID)
		if err != nil {
			t.Fatalf("read the lease: %v", err)
		}

		if err := earlier.Launch(t.Context(), lease, dockerSpec(),
			Job{RequestID: assigned.RequestID, Event: "push"}); err != nil {
			t.Fatalf("Launch: %v", err)
		}

		leases = append(leases, lease.ID)
	}

	for _, inst := range p.live {
		inst.Running, inst.Paused = !paused, paused
	}

	superseded := errTestSuperseded{}
	ledger := &supersededLedger{
		Allocator: a, inventory: superseded, launched: superseded, quarantined: superseded,
		mine: map[string]bool{}, claimable: map[string]bool{leases[0]: true},
	}
	r := New(ledger, host, &fakeJIT{setID: 7}, p, nil)

	if err := r.Recover(t.Context()); !supersededByPlane(err) {
		t.Fatalf("a superseded recovery answered %v, want the superseded verdict", err)
	}

	if got := slices.Sorted(slices.Values(ledger.claimed)); !slices.Equal(got, slices.Sorted(slices.Values(leases))) {
		t.Errorf("the recovery claimed %v, want every running instance's lease %v", got, leases)
	}

	if got := r.CustodyLeases(); !slices.Equal(got, leases[:1]) {
		t.Errorf("the recovery holds %v in custody, want only %v, the lease its claim moved", got, leases[:1])
	}

	if len(p.destroyed) != 0 {
		t.Errorf("a superseded recovery destroyed %v", p.destroyed)
	}
}
