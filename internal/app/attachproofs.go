package app

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/workspace"
)

// OPEN TERMINALS' RECHECKS WITHIN THE WORKSPACES APP'S ALLOWANCE (#2099). A terminal's recheck asks
// GitHub again whether the workspace's owner may still write its repository, three reads on the
// workspaces App's installation, and 128 open terminals' rechecks alone came to most of an installation's
// hourly allowance. A recheck now reuses a yes GitHub gave for the same proof, by every input the proof
// asks by, within half the terminal's own recheck interval, dated from when it was asked: any number of a
// person's terminals on one repository cost about one proof a window. A lost write access is still seen
// within one and a half recheck intervals and one recheck's own time at worst. A terminal's open and its
// preflight always ask afresh, and a no is never reused.

// ownerKey is one proof of an owner: of which repository by GitHub's ids and its name as the workspace
// recorded it, and who, by GitHub's id. A fresh proof asks by all of them (the name also choosing the App
// that serves it), so a repository whose id moved to another organisation, or whose name another took, is
// another proof.
type ownerKey struct {
	repository, organisation, owner int64
	name                            string
}

// ownerKeyOf is ws's proof's key, and whether ws records every id the proof asks by.
func ownerKeyOf(ws workspace.Workspace) (ownerKey, bool) {
	k := ownerKey{repository: ws.RepositoryID, organisation: ws.OrganisationID, owner: ws.OwnerID,
		name: strings.ToLower(ws.Repository)}

	return k, k.repository > 0 && k.organisation > 0 && k.owner > 0 && k.name != ""
}

// ownerYesKept is the longest a yes is kept, whatever reuses it: past it, it is swept. Every reuse window,
// half a recheck interval, is shorter.
const ownerYesKept = time.Hour

// ownerProofs is when GitHub last said yes for each proof, in memory only, forgotten for a person whose
// session the edge ended. Every no and every forgetting moves one generation, and a yes asked under an
// earlier one is never kept: a proof in flight when either lands answers its caller, as it would with
// nothing kept, and is not reused.
type ownerProofs struct {
	mu         sync.Mutex
	now        func() time.Time
	yes        map[ownerKey]time.Time
	generation uint64
	// inflight is each recheck's proof under way, which a recheck of the same proof under the same
	// generation joins rather than asking GitHub again, so rechecks at once cost one proof (#2102).
	inflight map[ownerKey]*ownerFlight
}

// ownerFlight is one recheck's proof under way: done closes once yes says GitHub's answer.
type ownerFlight struct {
	done       chan struct{}
	generation uint64
	yes        bool
}

func newOwnerProofs(now func() time.Time) *ownerProofs {
	return &ownerProofs{now: now, yes: map[ownerKey]time.Time{}, inflight: map[ownerKey]*ownerFlight{}}
}

// reusable says a yes for k within within is kept, or else names the recheck's proof under way it may join.
func (p *ownerProofs) reusable(k ownerKey, within time.Duration) (bool, *ownerFlight) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if at, ok := p.yes[k]; ok && p.now().Sub(at) < within {
		return true, nil
	}

	if f := p.inflight[k]; f != nil && f.generation == p.generation {
		return false, f
	}

	return false, nil
}

// joined says the proof f, waited for, said yes under the generation that is still current; anything else
// leaves its joiner to ask for itself.
func (p *ownerProofs) joined(ctx context.Context, f *ownerFlight) bool {
	select {
	case <-f.done:
	case <-ctx.Done():
		return false
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	return f.yes && f.generation == p.generation
}

// fly registers a recheck's proof of k under way, unless one of the current generation already is.
func (p *ownerProofs) fly(k ownerKey, generation uint64) *ownerFlight {
	p.mu.Lock()
	defer p.mu.Unlock()

	if cur := p.inflight[k]; cur != nil && cur.generation == generation {
		return nil
	}

	f := &ownerFlight{done: make(chan struct{}), generation: generation}
	p.inflight[k] = f

	return f
}

// land ends f with GitHub's answer, waking every recheck that joined it.
func (p *ownerProofs) land(k ownerKey, f *ownerFlight, yes bool) {
	if f == nil {
		return
	}

	p.mu.Lock()
	f.yes = yes
	if p.inflight[k] == f {
		delete(p.inflight, k)
	}
	p.mu.Unlock()

	close(f.done)
}

// begin is the generation and the time a proof begins at.
func (p *ownerProofs) begin() (uint64, time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.generation, p.now()
}

// answered keeps GitHub's answer for k to a proof asked at asked under generation: a yes only when no no and
// no forgetting came since it began; a no forgets k and moves the generation on. What is kept past
// ownerYesKept is swept.
func (p *ownerProofs) answered(k ownerKey, yes bool, asked time.Time, generation uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	for key, at := range p.yes {
		if now.Sub(at) >= ownerYesKept {
			delete(p.yes, key)
		}
	}

	switch {
	case !yes:
		delete(p.yes, k)
		p.generation++
	case p.generation == generation && asked.After(p.yes[k]):
		// AN OLDER YES NEVER REPLACES A NEWER ONE that answered first.
		p.yes[k] = asked
	}
}

// forget drops every yes kept for the people, whose sessions the edge ended, and any asked before now.
func (p *ownerProofs) forget(people []int64) {
	if p == nil {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	p.generation++

	for k := range p.yes {
		for _, person := range people {
			if k.owner == person {
				delete(p.yes, k)
			}
		}
	}
}

// prove is the owner's proof for ws, asked through ask: a recheck (reuse) takes a yes from within within;
// an open always asks afresh. Every answer is kept, as answered keeps it.
func (p *ownerProofs) prove(ctx context.Context, ws workspace.Workspace, reuse bool, within time.Duration,
	ask func(context.Context) *api.Refusal,
) *api.Refusal {
	k, recorded := ownerKeyOf(ws)
	if p == nil {
		return ask(ctx)
	}
	if !recorded {
		// KEPT FOR NOTHING, but a no still moves the generation, so no yes in flight is kept across it.
		refused := ask(ctx)
		if refused != nil {
			p.mu.Lock()
			p.generation++
			p.mu.Unlock()
		}

		return refused
	}

	var f *ownerFlight
	if reuse {
		kept, under := p.reusable(k, within)
		if kept || under != nil && p.joined(ctx, under) {
			return nil
		}
	}

	generation, asked := p.begin()
	if reuse {
		f = p.fly(k, generation)
	}

	// LANDED ON EVERY PATH, a panic's included, so no recheck that joined it waits on it for nothing.
	yes := false
	defer func() { p.land(k, f, yes) }()

	refused := ask(ctx)
	yes = refused == nil
	p.answered(k, yes, asked, generation)

	return refused
}
