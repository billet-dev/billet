package app

import (
	"context"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/state"
)

// cachePolicySource is the ledger's kill switch: every block, and one lookup asked of
// the ledger itself.
type cachePolicySource interface {
	CacheBlocks(ctx context.Context) ([]state.CacheBlock, error)
	CacheAllowed(ctx context.Context, kind, owner, repository string) (bool, error)
}

// policyRefresh is how old a copy of the kill switch may be before the next lookup
// reads it again, so a block an operator sets takes effect within it; policyStale is
// the oldest copy a lookup answers from while a read of the ledger is under way or
// has failed.
const (
	policyRefresh = 5 * time.Second
	policyStale   = 30 * time.Second
)

// cachePolicyCopy answers a node's kill-switch lookups from a copy of the blocks, read
// again once it is policyRefresh old by the one lookup that finds it so.
//
// A NODE ASKS BEFORE EVERY CACHE CALL, bounded at two seconds, and each ask was a read
// of the ledger through its four reader connections on a two-core controller. In a
// burst of jobs the reference plane answered some past the bound, and a node not
// answered serves by its last answer or not at all; one such lookup cost a job its
// sticky disk (#1772, #1773). The blocks change only when an operator runs
// `billet cache`, so a copy a few seconds old answers as the ledger does
// (state.CacheBlocksAllow holds the two to one rule).
//
// COULD-NOT-TELL IS NEVER ALLOWED: with no copy, or one past policyStale, the lookup
// asks the ledger as it always did, and its failure is the answer.
type cachePolicyCopy struct {
	source cachePolicySource
	now    func() time.Time

	mu         sync.Mutex
	blocks     []state.CacheBlock
	read       time.Time
	refreshing bool
}

func newCachePolicyCopy(source cachePolicySource) *cachePolicyCopy {
	return &cachePolicyCopy{source: source, now: time.Now}
}

// CacheAllowed answers one cache of one repository from the copy, reading it again
// first when it is policyRefresh old and no other lookup is reading it.
func (p *cachePolicyCopy) CacheAllowed(ctx context.Context, kind, owner, repository string) (bool, error) {
	p.mu.Lock()
	blocks, read := p.blocks, p.read
	age := p.now().Sub(read)
	refresh := !p.refreshing && (read.IsZero() || age >= policyRefresh)
	if refresh {
		p.refreshing = true
	}
	p.mu.Unlock()

	if refresh {
		fresh, err := p.source.CacheBlocks(ctx)

		p.mu.Lock()
		p.refreshing = false
		if err == nil {
			p.blocks, p.read = fresh, p.now()
		}
		p.mu.Unlock()

		if err == nil {
			return state.CacheBlocksAllow(fresh, kind, owner, repository)
		}
	}

	if !read.IsZero() && age < policyStale {
		return state.CacheBlocksAllow(blocks, kind, owner, repository)
	}

	return p.source.CacheAllowed(ctx, kind, owner, repository)
}
