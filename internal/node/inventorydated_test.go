package node

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
)

// markingLedger is the allocator with a mark that says, for each time it was read, whether the
// host's list had begun by then, and records the mark each reconciliation was handed.
type markingLedger struct {
	*alloc.Allocator

	listing *atomic.Bool

	mu sync.Mutex
	// marks is every mark answered, in order, and afterList whether the list had begun when each
	// was; handed is the mark each reconciliation was given.
	marks     []time.Time
	afterList []bool
	handed    []time.Time
}

func (l *markingLedger) InventoryMark() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()

	mark := time.Date(2026, 12, 18, 20, 0, len(l.marks), 0, time.UTC)
	l.marks = append(l.marks, mark)
	l.afterList = append(l.afterList, l.listing.Load())

	return mark
}

func (l *markingLedger) Reconcile(ctx context.Context, node string, running []string, listedAfter time.Time,
) (int, error) {
	l.mu.Lock()
	l.handed = append(l.handed, listedAfter)
	l.mu.Unlock()

	return l.Allocator.Reconcile(ctx, node, running, listedAfter)
}

// listingProvider is the fake provider whose List says that it has begun.
type listingProvider struct {
	*fakeProvider

	listing *atomic.Bool
}

func (p *listingProvider) List(ctx context.Context) ([]*provider.Instance, error) {
	// SET ONCE THE LIST BEGINS AND NEVER CLEARED, so a mark read after it returned is seen as read
	// after it began.
	p.listing.Store(true)

	return p.fakeProvider.List(ctx)
}

// A SWEEP AND A RECOVERY DATE THEIR LIST BY A MARK READ BEFORE IT IS BEGUN (#1163).
//
// The plane judges what a list omits as absent from the moment its mark names, so the mark must
// be one the list is known to be taken after: read before the provider is listed, and handed to
// the reconciliation with that very list, never one read after it began or none.
func TestASweepAndARecoveryDateTheirListByAMarkReadBeforeIt(t *testing.T) {
	t.Parallel()

	for name, run := range map[string]func(*Runner, context.Context) error{
		"a sweep":    (*Runner).Sweep,
		"a recovery": (*Runner).Recover,
	} {
		listing := &atomic.Bool{}
		p := &listingProvider{fakeProvider: &fakeProvider{kind: config.ProviderDocker}, listing: listing}
		a, host := newAllocatorWithHost(t)
		ledger := &markingLedger{Allocator: a, listing: listing}
		r := New(ledger, host, &fakeJIT{setID: 7}, p, nil)

		if err := run(r, t.Context()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		ledger.mu.Lock()
		marks, afterList, handed := ledger.marks, ledger.afterList, ledger.handed
		ledger.mu.Unlock()

		if len(handed) != 1 || len(marks) != 1 {
			t.Fatalf("%s read %d marks and reconciled %d times, want one of each", name, len(marks), len(handed))
		}

		if afterList[0] {
			t.Errorf("%s read its mark after its list had begun, so the list is not known to be taken after it",
				name)
		}

		if !handed[0].Equal(marks[0]) {
			t.Errorf("%s handed its reconciliation %v, want the mark it read before listing, %v", name, handed[0],
				marks[0])
		}
	}
}
