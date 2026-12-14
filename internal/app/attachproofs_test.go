package app

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// countingOwnerProver counts the owner proofs asked of GitHub and answers err, running during first and,
// while held is set, waiting on it.
type countingOwnerProver struct {
	mu     sync.Mutex
	asked  int
	err    error
	during func()
	held   chan struct{}
}

func (p *countingOwnerProver) ProveOwner(ctx context.Context, _ workspace.Workspace, _ string) error {
	p.mu.Lock()
	p.asked++
	during, held, err := p.during, p.held, p.err
	p.mu.Unlock()

	if during != nil {
		during()
	}
	if held != nil {
		// A READ ITS CONTEXT ENDED is GitHub not asked, could-not-tell, as a real read's is.
		select {
		case <-held:
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", workspacectl.ErrNotProved, ctx.Err())
		}
	}

	return err
}

func (p *countingOwnerProver) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.asked
}

func (p *countingOwnerProver) set(f func(p *countingOwnerProver)) {
	p.mu.Lock()
	defer p.mu.Unlock()

	f(p)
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

// recordedWorkspace is the attach rig's workspace with every id its owner's proof asks by.
func recordedWorkspace() workspace.Workspace {
	ws := aRunningPreviewWorkspace()
	ws.RepositoryID, ws.OrganisationID = 4242, 99

	return ws
}

// reusingAttach is the attach rig over recordedWorkspace, its proofs counted on clock, rechecked every
// five minutes.
func reusingAttach(t *testing.T) (*edgeAttach, *countingOwnerProver, *steppingClock) {
	t.Helper()

	clock := &steppingClock{at: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}
	prover := &countingOwnerProver{}
	a, _ := anAttach(attachProver{}, &attachStreams{})
	a.prover, a.owners, a.recheck = prover, newOwnerProofs(clock.now), 5*time.Minute
	a.ops = api.NewWorkspaceOps(attachWorkspaces{ws: recordedWorkspace()})

	return a, prover, clock
}

var errOwnerRefused = fmt.Errorf("%w: %w: %w", alloc.ErrWorkspaceRefused, workspacectl.ErrNotProved,
	github.ErrNoWriteAccess)

// A RECHECK REUSES GITHUB'S RECENT YES FOR THE SAME PROOF within half the recheck interval, and an open
// never does (#2099): opens ask, rechecks within the window ask nothing, one past it asks, a no is never
// reused, and a person whose session ended is asked again.
func TestARecheckReusesARecentOwnerProof(t *testing.T) {
	t.Parallel()

	a, prover, clock := reusingAttach(t)
	ws := recordedWorkspace()
	yes := func(reuse bool) {
		t.Helper()

		if refused := a.prove(t.Context(), ws, false, reuse); refused != nil {
			t.Fatalf("a proof GitHub answers yes was refused: %+v", refused)
		}
	}

	yes(false)
	yes(false)
	if prover.count() != 2 {
		t.Fatalf("two opens asked GitHub %d times, want twice", prover.count())
	}

	for range 3 {
		clock.add(40 * time.Second)
		yes(true)
	}
	if prover.count() != 2 {
		t.Errorf("rechecks within the window asked GitHub %d more times, want none", prover.count()-2)
	}

	clock.add(time.Minute)
	yes(true)
	if prover.count() != 3 {
		t.Errorf("a recheck past the window asked %d times in all, want 3", prover.count())
	}

	// A NO IS NEVER REUSED, and forgets the yes before it.
	prover.set(func(p *countingOwnerProver) { p.err = errOwnerRefused })
	if refused := a.prove(t.Context(), ws, false, false); refused == nil {
		t.Fatal("GitHub's no was not said")
	}
	prover.set(func(p *countingOwnerProver) { p.err = nil })
	before := prover.count()
	yes(true)
	if prover.count() != before+1 {
		t.Error("a recheck after a no reused a yes")
	}

	// A PERSON WHOSE SESSION ENDED IS ASKED AGAIN.
	a.owners.forget([]int64{ws.OwnerID})
	before = prover.count()
	yes(true)
	if prover.count() != before+1 {
		t.Error("a recheck after the owner's session ended reused a yes")
	}
}

// A YES IS REUSED ONLY FOR THE PROOF IT WAS, by every input the proof asks by: another repository, another
// organisation, another owner, another name for the same id, or a workspace missing an id asks afresh.
func TestAYesIsReusedOnlyForTheSameProof(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*workspace.Workspace){
		"another repository":   func(w *workspace.Workspace) { w.RepositoryID = 4343 },
		"another organisation": func(w *workspace.Workspace) { w.OrganisationID = 100 },
		"another owner":        func(w *workspace.Workspace) { w.OwnerID = 2002 },
		"a renamed repository": func(w *workspace.Workspace) { w.Repository = "acme/renamed" },
		"no repository id":     func(w *workspace.Workspace) { w.RepositoryID = 0 },
		"no organisation id":   func(w *workspace.Workspace) { w.OrganisationID = 0 },
	} {
		a, prover, _ := reusingAttach(t)
		if refused := a.prove(t.Context(), recordedWorkspace(), false, false); refused != nil {
			t.Fatal(refused)
		}

		other := recordedWorkspace()
		change(&other)
		if refused := a.prove(t.Context(), other, false, true); refused != nil || prover.count() != 2 {
			t.Errorf("%s: %+v, asked %d times; want asked afresh", name, refused, prover.count())
		}
	}

	// A WORKSPACE MISSING AN ID IS NEVER REUSED, EVEN FOR ITSELF.
	for name, change := range map[string]func(*workspace.Workspace){
		"no organisation id": func(w *workspace.Workspace) { w.OrganisationID = 0 },
		"no name":            func(w *workspace.Workspace) { w.Repository = "" },
		"no repository id":   func(w *workspace.Workspace) { w.RepositoryID = 0 },
	} {
		a, prover, _ := reusingAttach(t)
		partial := recordedWorkspace()
		change(&partial)
		_ = a.prove(t.Context(), partial, false, false) //nolint:errcheck // what it answers is not what this asks
		_ = a.prove(t.Context(), partial, false, true)  //nolint:errcheck // what it answers is not what this asks
		if prover.count() != 2 {
			t.Errorf("%s: its own recheck asked %d times in all, want it asked afresh", name, prover.count())
		}
	}

	// A NAME DIFFERING ONLY IN CASE IS THE SAME, as GitHub names it.
	a, prover, _ := reusingAttach(t)
	if refused := a.prove(t.Context(), recordedWorkspace(), false, false); refused != nil {
		t.Fatal(refused)
	}
	upper := recordedWorkspace()
	upper.Repository = "ACME/Api"
	if refused := a.prove(t.Context(), upper, false, true); refused != nil || prover.count() != 1 {
		t.Errorf("the same name in another case asked %d times", prover.count())
	}
}

// A YES ASKED BEFORE A NO, OR BEFORE ITS OWNER'S SESSION ENDED, IS NEVER KEPT AFTER IT: a proof held in
// flight while either lands answers its caller and is not reused by the next recheck.
func TestAYesAskedBeforeANoOrASignOutIsNotKept(t *testing.T) {
	t.Parallel()

	for name, meanwhile := range map[string]func(a *edgeAttach, prover *countingOwnerProver){
		"a no": func(a *edgeAttach, prover *countingOwnerProver) {
			prover.set(func(p *countingOwnerProver) { p.held, p.err = nil, errOwnerRefused })
			if refused := a.prove(t.Context(), recordedWorkspace(), false, false); refused == nil {
				t.Error("the no was not said")
			}
			prover.set(func(p *countingOwnerProver) { p.err = nil })
		},
		"a sign-out": func(a *edgeAttach, _ *countingOwnerProver) {
			a.owners.forget([]int64{recordedWorkspace().OwnerID})
		},
	} {
		a, prover, _ := reusingAttach(t)
		held := make(chan struct{})
		started := make(chan struct{})
		prover.set(func(p *countingOwnerProver) {
			p.held = held
			p.during = sync.OnceFunc(func() { close(started) })
		})

		done := make(chan *api.Refusal)
		go func() { done <- a.prove(t.Context(), recordedWorkspace(), false, false) }()
		<-started
		prover.set(func(p *countingOwnerProver) { p.during = nil })
		meanwhile(a, prover)
		close(held)
		if refused := <-done; refused != nil {
			t.Fatalf("%s: the earlier yes was refused to its caller: %+v", name, refused)
		}

		before := prover.count()
		if refused := a.prove(t.Context(), recordedWorkspace(), false, true); refused != nil || prover.count() != before+1 {
			t.Errorf("%s: a recheck after it: %+v, asked %d more; want asked afresh", name, refused,
				prover.count()-before)
		}
	}
}

// RECHECKS ASKING THE SAME AT ONCE ASK GITHUB ONCE, and the first going away cancels nothing for the others.
func TestRechecksAskingTogetherAskOnce(t *testing.T) {
	t.Parallel()

	a, prover, _ := reusingAttach(t)
	held := make(chan struct{})
	started := make(chan struct{})
	prover.set(func(p *countingOwnerProver) {
		p.held = held
		p.during = sync.OnceFunc(func() { close(started) })
	})

	first, cancel := context.WithCancel(t.Context())
	answers := make(chan *api.Refusal, 4)
	go func() { answers <- a.prove(first, recordedWorkspace(), false, true) }()
	<-started
	for range 3 {
		go func() { answers <- a.prove(t.Context(), recordedWorkspace(), false, true) }()
	}
	// The first caller goes away while the question is asked, and the others wait on it a moment.
	cancel()
	time.Sleep(50 * time.Millisecond)
	close(held)
	for range 4 {
		if refused := <-answers; refused != nil {
			t.Errorf("a recheck sharing the question was refused: %+v", refused)
		}
	}
	if prover.count() != 1 {
		t.Errorf("four rechecks asking at once asked GitHub %d times, want once", prover.count())
	}
}

// A SHARED TERMINAL'S WINDOW IS HALF ITS OWN FIVE-MINUTE RECHECK, whatever the deployment's: with a
// recheck of an hour, an owner's terminal reuses a yes for half an hour, and a collaborator's for two and a
// half minutes.
func TestASharedTerminalsWindowIsHalfItsOwnRecheck(t *testing.T) {
	t.Parallel()

	a, prover, clock := reusingAttach(t)
	a.recheck = time.Hour
	ws := recordedWorkspace()
	if refused := a.prove(t.Context(), ws, false, false); refused != nil {
		t.Fatal(refused)
	}
	if refused := a.prove(t.Context(), ws, true, false); refused != nil {
		t.Fatal(refused)
	}

	clock.add(10 * time.Minute)
	if refused := a.prove(t.Context(), ws, false, true); refused != nil || prover.count() != 2 {
		t.Errorf("an owner's recheck ten minutes on asked %d times in all, want the yes reused", prover.count())
	}
	if refused := a.prove(t.Context(), ws, true, true); refused != nil || prover.count() != 3 {
		t.Errorf("a collaborator's recheck ten minutes on asked %d times in all, want asked", prover.count())
	}
}

// A YES IS DATED FROM WHEN IT WAS ASKED, never from when GitHub answered: a slow answer leaves less of the
// window.
func TestAYesIsDatedFromWhenItWasAsked(t *testing.T) {
	t.Parallel()

	a, prover, clock := reusingAttach(t)
	prover.set(func(p *countingOwnerProver) { p.during = func() { clock.add(2 * time.Minute) } })
	if refused := a.prove(t.Context(), recordedWorkspace(), false, false); refused != nil {
		t.Fatal(refused)
	}
	prover.set(func(p *countingOwnerProver) { p.during = nil })

	// TWO AND A HALF MINUTES FROM THE ASKING, one from the answer.
	clock.add(time.Minute)
	if refused := a.prove(t.Context(), recordedWorkspace(), false, true); refused != nil || prover.count() != 2 {
		t.Errorf("a recheck past the window from the asking asked %d times in all, want 2", prover.count())
	}
}

// AN OPEN TERMINAL'S RECHECK, THROUGH THE ATTACH ITSELF, REUSES THE OPEN'S YES within the window, and asks
// once it has passed.
func TestAnOpenTerminalsRecheckReusesItsOpensYes(t *testing.T) {
	t.Parallel()

	a, prover, clock := reusingAttach(t)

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
	// AN OPEN ASKS AFRESH, even right after a yes a recheck could reuse.
	before := prover.count()
	again, refused := a.Open(t.Context(), theOwner(t), previewWS)
	if refused != nil {
		t.Fatalf("a second open: %+v", refused)
	}
	defer again.End()
	if prover.count() != before+1 {
		t.Errorf("an open right after a yes asked %d times, want once", prover.count()-before)
	}
}
