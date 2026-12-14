package app

import (
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/github"
)

// OPEN TERMINALS' RECHECKS WITHIN THE WORKSPACES APP'S ALLOWANCE (#2099). A terminal's recheck asks
// GitHub again whether the workspace's owner may still write its repository, three reads on the
// workspaces App's installation, and 128 open terminals' five-minute rechecks alone come to about 4,600
// of an installation's 5,000 reads an hour. Two things keep them within it:
//
//   - a recheck reuses a yes GitHub gave for the same owner of the same repository within half the
//     recheck interval, so any number of a person's terminals on one repository cost one proof a
//     window, and a lost write access is still seen within one and a half recheck intervals at worst;
//     a terminal's open and its preflight always ask afresh, and a no is never reused;
//   - a new terminal is refused while what GitHub last said is left of the installation's allowance is
//     less than its open terminals' rechecks need until it resets, so what is open keeps its rechecks.

// ownerKey is an owner of a repository, by GitHub's ids.
type ownerKey struct{ repository, owner int64 }

// ownerProofs is when GitHub last said yes for each owner of each repository, in memory only, forgotten
// for a person whose session the edge ended.
type ownerProofs struct {
	mu    sync.Mutex
	reuse time.Duration
	now   func() time.Time
	yes   map[ownerKey]time.Time
}

func newOwnerProofs(recheck time.Duration, now func() time.Time) *ownerProofs {
	return &ownerProofs{reuse: recheck / 2, now: now, yes: map[ownerKey]time.Time{}}
}

// recent says GitHub said yes for k within the reuse window: never for an owner or a repository not
// recorded by id, which answered keeps nothing for.
func (p *ownerProofs) recent(k ownerKey) bool {
	if p == nil {
		return false
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	at, ok := p.yes[k]

	return ok && p.now().Sub(at) < p.reuse
}

// answered keeps GitHub's answer for k: a yes is reusable from now, and anything else forgets one.
func (p *ownerProofs) answered(k ownerKey, yes bool) {
	if p == nil || k.repository <= 0 || k.owner <= 0 {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if yes {
		p.yes[k] = p.now()
	} else {
		delete(p.yes, k)
	}
}

// forget drops every yes kept for the people, whose sessions the edge ended.
func (p *ownerProofs) forget(people []int64) {
	if p == nil {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	for k := range p.yes {
		for _, person := range people {
			if k.owner == person {
				delete(p.yes, k)
			}
		}
	}
}

// The reads one open terminal's recheck may take, worst case: a collaborator's proof and its owner's,
// three each; and the margin kept beside what open terminals need.
const (
	recheckReads    = 6
	allowanceMargin = 50
)

// refuseAttachAllowance is a new terminal held back for the allowance open terminals need.
func refuseAttachAllowance(reset time.Time) *api.Refusal {
	return &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: fmt.Sprintf("GitHub's allowance for this repository's workspaces App is nearly spent this hour, "+
			"and what is left is kept for the terminals already open; try again after %s",
			reset.UTC().Format("15:04 UTC"))}
}

// spareFor is nil when the allowance a, as GitHub last said it at the moment it said it, leaves what open
// terminals' rechecks need until it resets; otherwise the refusal. An allowance never heard, or one
// whose window has passed, holds nothing back: not knowing it is never a no.
func spareFor(a github.Allowance, known bool, open int64, recheck time.Duration, now time.Time) *api.Refusal {
	if !known || !now.Before(a.Reset) || recheck <= 0 {
		return nil
	}

	rechecks := int64(a.Reset.Sub(now)/recheck) + 1
	need := open*recheckReads*rechecks + allowanceMargin

	if int64(a.Remaining) < need {
		return refuseAttachAllowance(a.Reset)
	}

	return nil
}
