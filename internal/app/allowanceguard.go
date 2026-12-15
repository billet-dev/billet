package app

import (
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/edge"
	"github.com/billet-dev/billet/internal/github"
)

// THE WORKSPACES APP'S ALLOWANCE IS KEPT FOR OPEN TERMINALS' RECHECKS (#2102). A recheck GitHub rate-limits
// ends its terminal, so a new terminal's open and its preflight are held back while what GitHub last said is
// left of the installation's hourly allowance would not cover them and the rechecks the open terminals on
// that installation need until it resets. Every request any workspaces client makes feeds the one record
// (github.Allowances); only opens and preflights are refused by it.

// workspacesAllowances is the process's one record of each workspaces installation's allowance, which every
// WorkspaceAccess counts into, whoever built it and whichever key it signs with.
var workspacesAllowances = github.NewAllowances()

// The reads one proof costs, every one on the installation's bucket (its proof token's mint is the App's JWT
// and costs it nothing): an owner's write access is its repository by id, its login and its permission; a
// collaborator's, its repository, its login and its role (TestAProofCostsTheReadsTheGuardCounts).
const (
	ownerProofReads   = 3
	granteeProofReads = 3
)

// attachCost is what an open or a preflight asks of GitHub: the owner's proof, and a collaborator's own, at
// most twice (their write, then their sight, to word a refusal) at the API's decision and twice again at the
// last check, should a refusal meanwhile have forgotten the first.
func attachCost(owner bool) int64 {
	if owner {
		return ownerProofReads
	}

	return ownerProofReads + 4*granteeProofReads
}

// openTerminal is one open terminal's claim on its installation's allowance: its owner's proof, which every
// terminal of that owner shares, and whether its every recheck asks a collaborator's proof of its own.
type openTerminal struct {
	owner  ownerKey
	shared bool
}

// allowanceGuard holds a terminal's open back while its installation's allowance would not cover it and the
// rechecks of the terminals open on it until the allowance resets.
type allowanceGuard struct {
	mu      sync.Mutex
	now     func() time.Time
	recheck time.Duration
	// stated is an installation's allowance as GitHub last stated it.
	stated func(installation int64) (github.RESTBudget, bool)
	// asking is what opens and preflights under way have taken and not yet asked, and open the terminals
	// each installation's rechecks are reserved for.
	asking map[int64]int64
	open   map[int64]map[*openTerminal]struct{}
}

func newAllowanceGuard(now func() time.Time, recheck time.Duration,
	stated func(installation int64) (github.RESTBudget, bool),
) *allowanceGuard {
	return &allowanceGuard{now: now, recheck: recheck, stated: stated, asking: map[int64]int64{},
		open: map[int64]map[*openTerminal]struct{}{}}
}

// demand is what installation's open terminals' rechecks ask of GitHub for the next left of the hour, as
// #2099 asks them: an owner's proof once a half interval for every owner, however many terminals share it
// (the shortest interval among them, rechecks under way at once asking one), once more for a proof
// already under way, whose reads are not all spent, and once more for each of its terminals, whose
// recheck asks again when a proof it joined answered no, and ends it; and a collaborator's own proof at
// every one of their rechecks, once more for one under way, and once more for the recheck that ends it,
// which asks their sight after their write to word its refusal. Every count is rounded up, so the guard
// errs toward the rechecks.
func (g *allowanceGuard) demand(installation int64, left time.Duration, extra *openTerminal) int64 {
	owners := map[ownerKey]time.Duration{}
	var reads int64

	count := func(t *openTerminal) {
		reads += ownerProofReads
		every := edge.AttachRecheckEvery(g.recheck, t.shared)
		if half := every / 2; owners[t.owner] == 0 || half < owners[t.owner] {
			owners[t.owner] = half
		}
		if t.shared {
			reads += granteeProofReads * (windows(left, every) + 2)
		}
	}
	for t := range g.open[installation] {
		count(t)
	}
	if extra != nil {
		count(extra)
	}
	for _, half := range owners {
		reads += ownerProofReads * (windows(left, half) + 1)
	}

	return reads
}

// guardRef is where a served edge's guard is published for a scrape to read: none until it is, and a nil
// ref holds none.
type guardRef struct {
	p atomic.Pointer[allowanceGuard]
}

func (r *guardRef) load() *allowanceGuard {
	if r == nil {
		return nil
	}

	return r.p.Load()
}

func (r *guardRef) store(g *allowanceGuard) {
	if r != nil {
		r.p.Store(g)
	}
}

// guardedBy is e holding a terminal's open and its preflight to the allowance allowances records of the
// workspaces App installation cfg names for its repository, against the rechecks of the terminals open on
// it at e's own interval.
func (e *edgeAttach) guardedBy(cfg *config.Config, allowances *github.Allowances) *edgeAttach {
	e.guard = newAllowanceGuard(time.Now, e.recheck, func(installation int64) (github.RESTBudget, bool) {
		return allowances.Of(GitHubAPIBase, installation)
	})
	e.installationOf = func(repository string) (int64, bool) { return workspacesInstallation(cfg, repository) }

	return e
}

// windows is how many times something asked every every is asked in left, rounded up, and once at least.
func windows(left, every time.Duration) int64 {
	if every <= 0 {
		return 1
	}

	return max(1, int64(math.Ceil(float64(left)/float64(every))))
}

// admit takes cost (and, for an open, term's rechecks) from installation's allowance, or refuses: true while
// what GitHub last said is left covers it beside what opens under way and open terminals hold. An allowance
// GitHub never stated, or one whose hour has passed, is not known short and admits. done gives back what
// was taken to ask, and keep, for an open that succeeded, leaves term's claim until its release.
func (g *allowanceGuard) admit(installation, cost int64, term *openTerminal) (done func(keep bool), release func(),
	ok bool,
) {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.now()
	if b, stated := g.stated(installation); stated && now.Before(b.Reset) {
		need := g.asking[installation] + cost + g.demand(installation, b.Reset.Sub(now), term)
		if need > b.Remaining {
			return nil, nil, false
		}
	}

	g.asking[installation] += cost
	if term != nil {
		if g.open[installation] == nil {
			g.open[installation] = map[*openTerminal]struct{}{}
		}
		g.open[installation][term] = struct{}{}
	}

	var once sync.Once
	release = func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()

			delete(g.open[installation], term)
			if len(g.open[installation]) == 0 {
				delete(g.open, installation)
			}
		})
	}

	var asked sync.Once
	done = func(keep bool) {
		asked.Do(func() {
			g.mu.Lock()
			g.asking[installation] -= cost
			if g.asking[installation] <= 0 {
				delete(g.asking, installation)
			}
			g.mu.Unlock()

			if term != nil && !keep {
				release()
			}
		})
	}

	return done, release, true
}

// held is each installation's reads its open terminals' rechecks are reserved, for a scrape.
func (g *allowanceGuard) held() map[int64]int64 {
	g.mu.Lock()
	defer g.mu.Unlock()

	out := map[int64]int64{}
	now := g.now()
	for installation := range g.open {
		left := time.Hour
		if b, ok := g.stated(installation); ok && now.Before(b.Reset) {
			left = b.Reset.Sub(now)
		}
		out[installation] = g.demand(installation, left, nil)
	}

	return out
}
