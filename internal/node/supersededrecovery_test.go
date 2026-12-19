package node

import (
	"context"
	"errors"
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

// supersededLedger is the allocator as a superseded process meets it over the wire: every set
// it reads its recovery through answers superseded, and a lease answers only where this process
// may still maintain it (mine); any other lease is refused superseded, or, while unread is set,
// goes unanswered.
type supersededLedger struct {
	*alloc.Allocator

	mine   map[string]bool
	unread bool
}

func (l *supersededLedger) Reconcile(context.Context, string, []string, time.Time) (int, error) {
	return 0, errTestSuperseded{}
}

func (l *supersededLedger) LaunchedLeaseIDs(context.Context, string) (map[string]bool, error) {
	return nil, errTestSuperseded{}
}

func (l *supersededLedger) QuarantinedLeaseIDs(context.Context, string) (map[string]bool, error) {
	return nil, errTestSuperseded{}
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
// Two jobs an earlier process left run here. The plane answers this recovery's sets superseded,
// and lets it read only the lease of the job it may still maintain: that job is adopted into
// custody, the other is left alone, nothing is destroyed, and the recovery answers the verdict,
// so the loop drains rather than registering again. A lease read that then fails for another
// reason does not take the verdict's place.
func TestASupersededRecoveryKeepsTheVerdictAndAdoptsWhatItMayMaintain(t *testing.T) {
	t.Parallel()

	for _, unread := range []bool{false, true} {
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

		ledger := &supersededLedger{Allocator: a, mine: map[string]bool{leases[0]: true}, unread: unread}
		r := New(ledger, host, &fakeJIT{setID: 7}, p, nil)

		err := r.Recover(t.Context())
		if !supersededByPlane(err) {
			t.Fatalf("unread %v: a superseded recovery answered %v, want the superseded verdict", unread, err)
		}

		if got := r.CustodyLeases(); !slices.Equal(got, leases[:1]) {
			t.Errorf("unread %v: the superseded recovery holds %v in custody, want only %v, the lease it may "+
				"maintain", unread, got, leases[:1])
		}

		if len(p.destroyed) != 0 {
			t.Errorf("unread %v: a superseded recovery destroyed %v", unread, p.destroyed)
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
