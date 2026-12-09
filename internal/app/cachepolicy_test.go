package app

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/state"
)

// fakePolicySource is a ledger's kill switch: its blocks, how many times each was
// read, and a failure each read returns while fail is set.
type fakePolicySource struct {
	mu      sync.Mutex
	blocks  []state.CacheBlock
	fail    bool
	gate    chan struct{}
	reads   atomic.Int64
	lookups atomic.Int64
}

var errLedgerUnread = errors.New("the ledger could not be read")

func (f *fakePolicySource) CacheBlocks(context.Context) ([]state.CacheBlock, error) {
	f.reads.Add(1)

	if f.gate != nil {
		<-f.gate
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.fail {
		return nil, errLedgerUnread
	}

	return append([]state.CacheBlock(nil), f.blocks...), nil
}

func (f *fakePolicySource) CacheAllowed(_ context.Context, kind, owner, repository string) (bool, error) {
	f.lookups.Add(1)

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.fail {
		return false, errLedgerUnread
	}

	return state.CacheBlocksAllow(f.blocks, kind, owner, repository)
}

func (f *fakePolicySource) set(fail bool, blocks ...state.CacheBlock) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.fail, f.blocks = fail, blocks
}

// A COPY ANSWERS EVERY LOOKUP WITHIN policyRefresh FROM ONE READ, reads again once it
// is that old, so a block set meanwhile takes effect then; answers from a copy under
// policyStale while a read fails; and asks the ledger itself, whose failure is the
// answer, once the copy is past policyStale. Could-not-tell is never allowed.
func TestTheKillSwitchIsAnsweredFromACopyReadAgainEveryFewSeconds(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_000_000, 0)
	source := &fakePolicySource{}
	p := newCachePolicyCopy(source)
	p.now = func() time.Time { return now }

	ask := func() (bool, error) { return p.CacheAllowed(t.Context(), "go", "acme", "api") }

	for range 50 {
		if allowed, err := ask(); !allowed || err != nil {
			t.Fatalf("an unblocked cache was answered %t, %v", allowed, err)
		}
	}

	if got := source.reads.Load(); got != 1 {
		t.Fatalf("fifty lookups within %v read the ledger %d times, want once", policyRefresh, got)
	}

	// A BLOCK SET NOW TAKES EFFECT ONCE THE COPY IS policyRefresh OLD, not before.
	source.set(false, state.CacheBlock{Kind: "go", Owner: "acme"})

	now = now.Add(policyRefresh - time.Second)
	if allowed, err := ask(); !allowed || err != nil || source.reads.Load() != 1 {
		t.Fatalf("a copy younger than policyRefresh answered %t, %v after %d reads, want the copy unread",
			allowed, err, source.reads.Load())
	}

	now = now.Add(time.Second)
	if allowed, err := ask(); allowed || err != nil || source.reads.Load() != 2 {
		t.Fatalf("a copy policyRefresh old answered %t, %v after %d reads, want the block read again",
			allowed, err, source.reads.Load())
	}

	// A FAILED READ LEAVES THE COPY ANSWERING while it is under policyStale.
	source.set(true, state.CacheBlock{Kind: "go", Owner: "acme"})

	now = now.Add(policyStale - time.Second)
	if allowed, err := ask(); allowed || err != nil || source.lookups.Load() != 0 {
		t.Fatalf("with the ledger unread and the copy under %v, the lookup answered %t, %v (%d asked of "+
			"the ledger), want the copy's block", policyStale, allowed, err, source.lookups.Load())
	}

	// PAST policyStale THE LEDGER IS ASKED, and its failure is the answer.
	now = now.Add(time.Second)
	if allowed, err := ask(); allowed || !errors.Is(err, errLedgerUnread) || source.lookups.Load() != 1 {
		t.Fatalf("with the ledger unread and the copy %v old, the lookup answered %t, %v (%d asked), want "+
			"the ledger's failure", policyStale, allowed, err, source.lookups.Load())
	}

	// AND THE NEXT READ THAT SUCCEEDS IS THE COPY AGAIN.
	source.set(false)
	if allowed, err := ask(); !allowed || err != nil {
		t.Fatalf("once the ledger answered again the lookup said %t, %v, want allowed", allowed, err)
	}
}

// A LOOKUP THAT CANNOT TELL WITHOUT A COPY ASKS THE LEDGER: with no copy yet and the
// read failing, the ledger's own failure is the answer, never allowed.
func TestAKillSwitchWithNoCopyAsksTheLedger(t *testing.T) {
	t.Parallel()

	source := &fakePolicySource{fail: true}
	p := newCachePolicyCopy(source)

	if allowed, err := p.CacheAllowed(t.Context(), "go", "acme", "api"); allowed || !errors.Is(err, errLedgerUnread) {
		t.Fatalf("with no copy and the ledger unread the lookup answered %t, %v, want the ledger's failure",
			allowed, err)
	}
}

// ONE READ AT A TIME: lookups that find the copy old while another reads it answer
// from the copy rather than reading too.
func TestOneLookupReadsTheKillSwitchAtATime(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_000_000, 0)
	source := &fakePolicySource{}
	p := newCachePolicyCopy(source)

	var clock sync.Mutex
	p.now = func() time.Time {
		clock.Lock()
		defer clock.Unlock()

		return now
	}

	if _, err := p.CacheAllowed(t.Context(), "go", "acme", "api"); err != nil {
		t.Fatal(err)
	}

	clock.Lock()
	now = now.Add(policyRefresh)
	clock.Unlock()

	source.gate = make(chan struct{})

	reading := make(chan error, 1)
	go func() {
		_, err := p.CacheAllowed(t.Context(), "go", "acme", "api")
		reading <- err
	}()

	for deadline := time.Now().Add(10 * time.Second); source.reads.Load() < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the lookup that found the copy old never began its read")
		}
	}

	for range 20 {
		if allowed, err := p.CacheAllowed(t.Context(), "go", "acme", "api"); !allowed || err != nil {
			t.Fatalf("a lookup beside a read under way answered %t, %v", allowed, err)
		}
	}

	close(source.gate)

	if err := <-reading; err != nil {
		t.Fatal(err)
	}

	if got := source.reads.Load(); got != 2 {
		t.Errorf("twenty lookups beside one read under way read the ledger %d times in all, want 2", got)
	}
}

// THE CONTROLLER'S WIRE ANSWERS THE KILL SWITCH FROM THE COPY: ServeWire hands
// ServeNodeWire a cachePolicyCopy, never the ledger itself, which would ask it for every
// lookup again. Read from the call site, since a control plane assembled whole is not
// what this needs.
func TestTheControllersWireAnswersTheKillSwitchFromTheCopy(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "controlplane.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	var calls, copies int

	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}

		if fn, ok := call.Fun.(*ast.Ident); !ok || fn.Name != "ServeNodeWire" {
			return true
		}

		calls++

		// THE POLICY IS ServeNodeWire's NINTH ARGUMENT (index 8), after the context, the
		// config, the access, the plane, the store, the JIT sources, the revocations and
		// the enrollments.
		if len(call.Args) > 8 {
			if policy, ok := call.Args[8].(*ast.CallExpr); ok {
				if fn, ok := policy.Fun.(*ast.Ident); ok && fn.Name == "newCachePolicyCopy" {
					copies++
				}
			}
		}

		return true
	})

	if calls != 1 || copies != 1 {
		t.Errorf("controlplane.go calls ServeNodeWire %d times, %d of them with newCachePolicyCopy as its "+
			"policy; want one call, with the copy", calls, copies)
	}
}
