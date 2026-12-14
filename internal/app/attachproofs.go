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
}

func newOwnerProofs(now func() time.Time) *ownerProofs {
	return &ownerProofs{now: now, yes: map[ownerKey]time.Time{}}
}

// recent says GitHub said yes for k less than within ago, dated from when it was asked.
func (p *ownerProofs) recent(k ownerKey, within time.Duration) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	at, ok := p.yes[k]

	return ok && p.now().Sub(at) < within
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

	if reuse && p.recent(k, within) {
		return nil
	}

	generation, asked := p.begin()
	refused := ask(ctx)
	p.answered(k, refused == nil, asked, generation)

	return refused
}
