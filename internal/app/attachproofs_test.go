package app

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// countingOwnerProver counts the owner proofs asked of GitHub and answers err.
type countingOwnerProver struct {
	mu    sync.Mutex
	asked int
	err   error
}

func (p *countingOwnerProver) ProveOwner(context.Context, workspace.Workspace, string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.asked++

	return p.err
}

func (p *countingOwnerProver) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.asked
}

// steppingClock is a clock a test moves.
type steppingClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *steppingClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.at
}

func (c *steppingClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.at = c.at.Add(d)
}

// A RECHECK REUSES GITHUB'S RECENT YES FOR THE SAME OWNER OF THE SAME REPOSITORY, within half the recheck
// interval, and an open never does (#2099): an open asks, rechecks within the window ask nothing, one past
// it asks again, a no is never reused, and a person whose session ended is asked again.
func TestARecheckReusesARecentOwnerProof(t *testing.T) {
	t.Parallel()

	clock := &steppingClock{at: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}
	prover := &countingOwnerProver{}
	a, _ := anAttach(attachProver{}, &attachStreams{})
	a.prover = prover
	a.owners = newOwnerProofs(5*time.Minute, clock.now)
	ws := aRunningPreviewWorkspace()
	ws.RepositoryID = 4242
	// yes proves w's owner, reusing a recent yes where reuse says so, and must be answered yes.
	yes := func(w workspace.Workspace, reuse bool) {
		t.Helper()

		if refused := a.prove(t.Context(), w, false, reuse); refused != nil {
			t.Fatalf("a proof GitHub answers yes was refused: %+v", refused)
		}
	}

	// AN OPEN ASKS, AND A SECOND OPEN ASKS AGAIN.
	for range 2 {
		if refused := a.prove(t.Context(), ws, false, false); refused != nil {
			t.Fatalf("an open's proof: %+v", refused)
		}
	}
	if prover.count() != 2 {
		t.Fatalf("two opens asked GitHub %d times, want twice", prover.count())
	}

	// RECHECKS WITHIN HALF THE INTERVAL ASK NOTHING.
	for range 3 {
		clock.add(30 * time.Second)
		if refused := a.prove(t.Context(), ws, false, true); refused != nil {
			t.Fatalf("a recheck's proof: %+v", refused)
		}
	}
	if prover.count() != 2 {
		t.Errorf("rechecks within the window asked GitHub %d more times, want none", prover.count()-2)
	}

	// PAST HALF THE INTERVAL FROM THE LAST YES, a recheck asks.
	clock.add(2 * time.Minute)
	if refused := a.prove(t.Context(), ws, false, true); refused != nil || prover.count() != 3 {
		t.Errorf("a recheck past the window: %+v, asked %d times; want asked", refused, prover.count())
	}

	// ANOTHER OWNER OR REPOSITORY IS ITS OWN.
	other := ws
	other.RepositoryID = 4343
	yes(other, true)
	if prover.count() != 4 {
		t.Errorf("another repository's recheck reused this one's yes")
	}

	// A NO IS NEVER REUSED, and forgets the yes before it.
	prover.mu.Lock()
	prover.err = fmt.Errorf("%w: %w: %w", alloc.ErrWorkspaceRefused, workspacectl.ErrNotProved, github.ErrNoWriteAccess)
	prover.mu.Unlock()
	if refused := a.prove(t.Context(), ws, false, false); refused == nil {
		t.Fatal("GitHub's no was not said")
	}
	prover.mu.Lock()
	prover.err = nil
	prover.mu.Unlock()
	before := prover.count()
	yes(ws, true)
	if prover.count() != before+1 {
		t.Error("a recheck after a no reused a yes")
	}

	// A PERSON WHOSE SESSION ENDED IS ASKED AGAIN.
	a.owners.forget([]int64{ws.OwnerID})
	before = prover.count()
	yes(ws, true)
	if prover.count() != before+1 {
		t.Error("a recheck after the owner's session ended reused a yes")
	}

	// AN OWNER OR A REPOSITORY NOT RECORDED BY ID IS NEVER REUSED.
	unrecorded := ws
	unrecorded.RepositoryID = 0
	yes(unrecorded, false)
	before = prover.count()
	yes(unrecorded, true)
	if prover.count() != before+1 {
		t.Error("a recheck reused a yes for a repository not recorded by id")
	}
}

// A NEW TERMINAL IS HELD BACK FOR WHAT OPEN ONES' RECHECKS NEED OF GITHUB'S ALLOWANCE (#2099): ten open
// terminals rechecked every five minutes need 6 reads each a recheck, seven rechecks before a reset half an
// hour away, and a margin of 50; an allowance never heard, or past its reset, holds nothing back.
func TestANewTerminalIsHeldBackForOpenTerminalsRechecks(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	reset := now.Add(30 * time.Minute)
	need := int64(10*6*7 + 50)

	allowance := func(remaining int64) github.Allowance {
		return github.Allowance{Remaining: int(remaining), Limit: 5000, Reset: reset, At: now}
	}

	if refused := spareFor(allowance(need), true, 10, 5*time.Minute, now); refused != nil {
		t.Errorf("exactly what open terminals need: %+v, want admitted", refused)
	}
	refused := spareFor(allowance(need-1), true, 10, 5*time.Minute, now)
	if refused == nil || refused.Status != http.StatusServiceUnavailable || !strings.Contains(refused.Message, "12:30 UTC") {
		t.Errorf("one read short: %+v, want 503 saying when it resets", refused)
	}
	if refused := spareFor(allowance(0), false, 10, 5*time.Minute, now); refused != nil {
		t.Errorf("an allowance never heard: %+v, want admitted", refused)
	}
	if refused := spareFor(allowance(0), true, 10, 5*time.Minute, reset); refused != nil {
		t.Errorf("an allowance past its reset: %+v, want admitted", refused)
	}
}

// THE ATTACH HOLDS A NEW TERMINAL BACK BEFORE IT ASKS GITHUB ANYTHING, and counts what it holds open.
func TestTheAttachHoldsANewTerminalBackForTheAllowance(t *testing.T) {
	t.Parallel()

	prover := &countingOwnerProver{}
	a, _ := anAttach(attachProver{}, &attachStreams{})
	a.prover = prover
	a.recheck = 5 * time.Minute
	a.allowance = func(string) (github.Allowance, bool) {
		return github.Allowance{Remaining: 10, Limit: 5000, Reset: time.Now().Add(time.Hour), At: time.Now()}, true
	}

	_, refused := a.Open(t.Context(), theOwner(t), previewWS)
	if refused == nil || refused.Status != http.StatusServiceUnavailable || prover.count() != 0 {
		t.Errorf("an open with the allowance spent: %+v, GitHub asked %d times; want 503 asking nothing",
			refused, prover.count())
	}

	a.allowance = func(string) (github.Allowance, bool) { return github.Allowance{}, false }
	att, refused := a.Open(t.Context(), theOwner(t), previewWS)
	if refused != nil {
		t.Fatalf("an open with the allowance unknown: %+v", refused)
	}
	if a.open.Load() != 1 {
		t.Errorf("one open terminal counted %d", a.open.Load())
	}
	att.End()
	att.End()
	if a.open.Load() != 0 {
		t.Errorf("an ended terminal left %d counted", a.open.Load())
	}
}

// THE EDGE'S ATTACH IS BUILT WITH BOTH, AND ITS SESSIONS' ENDS FORGET WHAT IT KEEPS.
func TestTheEdgesAttachReusesAndGuardsAndForgets(t *testing.T) {
	t.Parallel()

	body := bodyOfFunc(t, "edge.go", "func serveEdge(")
	for _, want := range []string{"owners: newOwnerProofs(e.Recheck(), time.Now)", "recheck: e.Recheck()",
		"attach.allowance = workspaces.access.AllowanceFor", "opts.PeopleSignedOut = attach.owners.forget"} {
		if !strings.Contains(body, want) {
			t.Errorf("serveEdge does not say %q", want)
		}
	}
}

// AN OPEN TERMINAL'S RECHECK, THROUGH THE ATTACH ITSELF, REUSES THE OPEN'S YES within the window, and asks
// once it has passed (#2099).
func TestAnOpenTerminalsRecheckReusesItsOpensYes(t *testing.T) {
	t.Parallel()

	clock := &steppingClock{at: time.Now()}
	prover := &countingOwnerProver{}
	a, _ := anAttach(attachProver{}, &attachStreams{})
	a.prover = prover
	a.owners = newOwnerProofs(5*time.Minute, clock.now)
	recorded := aRunningPreviewWorkspace()
	recorded.RepositoryID = 4242
	a.ops = api.NewWorkspaceOps(attachWorkspaces{ws: recorded})

	att, refused := a.Open(t.Context(), theOwner(t), previewWS)
	if refused != nil {
		t.Fatalf("open: %+v", refused)
	}
	defer att.End()

	opened := prover.count()
	clock.add(time.Minute)
	if refused := a.Recheck(t.Context(), theOwner(t), previewWS); refused != nil || prover.count() != opened {
		t.Errorf("a recheck a minute after the open: %+v, asked %d more; want the open's yes reused", refused,
			prover.count()-opened)
	}

	clock.add(2 * time.Minute)
	if refused := a.Recheck(t.Context(), theOwner(t), previewWS); refused != nil || prover.count() != opened+1 {
		t.Errorf("a recheck past the window: %+v, asked %d more; want asked once", refused, prover.count()-opened)
	}
}
