package app

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/workspace"
)

// OPEN TERMINALS' RECHECKS WITHIN THE WORKSPACES APP'S ALLOWANCE (#2099). A terminal's recheck asks
// GitHub again whether the workspace's owner may still write its repository, three reads on the
// workspaces App's installation, and 128 open terminals' rechecks alone came to most of an installation's
// hourly allowance. A recheck now reuses a yes GitHub gave for the same proof, by every input the proof
// asks by, within half the terminal's own recheck interval, and rechecks asking the same at once ask
// GitHub once: any number of a person's terminals on one repository cost one proof a window. A lost write
// access is still seen within one and a half recheck intervals and one recheck's own time at worst. A
// terminal's open and its preflight always ask afresh, and a no is never reused.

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

// ownerProofs is when GitHub last said yes for each proof, in memory only, forgotten for a person whose
// session the edge ended. Each no and each forgetting moves a generation, so a yes asked before it is
// never kept after it.
type ownerProofs struct {
	mu  sync.Mutex
	now func() time.Time
	yes map[ownerKey]time.Time
	// gen is each key's generation and owners each owner's, moved by a no and a forgetting.
	gen    map[ownerKey]uint64
	owners map[int64]uint64

	asking singleflight.Group
}

func newOwnerProofs(now func() time.Time) *ownerProofs {
	return &ownerProofs{now: now, yes: map[ownerKey]time.Time{}, gen: map[ownerKey]uint64{},
		owners: map[int64]uint64{}}
}

// recent says GitHub said yes for k less than within ago, dated from the start of the read that asked.
func (p *ownerProofs) recent(k ownerKey, within time.Duration) bool {
	if p == nil {
		return false
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	at, ok := p.yes[k]
	if ok && p.now().Sub(at) >= within {
		delete(p.yes, k)

		return false
	}

	return ok
}

// generation is k's generation and its owner's, read as a proof begins.
func (p *ownerProofs) generation(k ownerKey) (uint64, uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.gen[k], p.owners[k.owner]
}

// answered keeps GitHub's answer for k, to a proof begun at asked under generations gen and owner: a yes is
// kept only when no no and no forgetting came since it began; anything else forgets k and moves it on.
func (p *ownerProofs) answered(k ownerKey, yes bool, asked time.Time, gen, owner uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if !yes {
		delete(p.yes, k)
		p.gen[k]++

		return
	}

	if p.gen[k] != gen || p.owners[k.owner] != owner {
		return
	}

	p.yes[k] = asked
}

// forget drops every yes kept for the people, whose sessions the edge ended, and any asked before now.
func (p *ownerProofs) forget(people []int64) {
	if p == nil {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	for _, person := range people {
		p.owners[person]++

		for k := range p.yes {
			if k.owner == person {
				delete(p.yes, k)
			}
		}
	}
}

// sharedAskWait bounds a question rechecks share, which no one of them may cancel for the others: a
// recheck's own bound, the edge's, ends what waits on it.
const sharedAskWait = 30 * time.Second

// prove is the owner's proof for ws, asked through ask: a recheck (reuse) takes a yes from within within,
// and shares one question with every recheck asking the same at once, worded the same (shared); an open
// always asks afresh.
func (p *ownerProofs) prove(ctx context.Context, ws workspace.Workspace, shared, reuse bool,
	within time.Duration, ask func(context.Context) *api.Refusal,
) *api.Refusal {
	k, recorded := ownerKeyOf(ws)
	if p == nil || !recorded {
		return ask(ctx)
	}

	if reuse && p.recent(k, within) {
		return nil
	}

	once := func(ctx context.Context) *api.Refusal {
		gen, owner := p.generation(k)
		asked := p.now()

		refused := ask(ctx)
		p.answered(k, refused == nil, asked, gen, owner)

		return refused
	}

	if !reuse {
		return once(ctx)
	}

	// RECHECKS ASKING THE SAME AT ONCE ASK GITHUB ONCE, each taking its answer, on a bound of the
	// question's own: the first to ask going away never cancels it for the others.
	answer, err, _ := p.asking.Do(fmt.Sprintf("%d/%d/%d/%t/%s", k.repository, k.organisation, k.owner, shared, k.name),
		func() (any, error) {
			own, cancel := context.WithTimeout(context.WithoutCancel(ctx), sharedAskWait)
			defer cancel()

			return once(own), nil
		})

	refused, ok := answer.(*api.Refusal)
	if err != nil || !ok {
		return refuseAttachUnproved
	}

	return refused
}
