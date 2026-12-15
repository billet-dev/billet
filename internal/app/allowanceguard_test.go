package app

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/workspace"
)

// strangerGrant is user 3003's session grant, whom no workspace here is shared with.
func strangerGrant(t *testing.T) *webauth.Grant {
	t.Helper()

	return webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Subject: "mallory",
		SubjectID: "3003"}, webauth.NewScope([]string{"acme"}, nil), time.Now().Add(time.Hour))
}

// A PROOF COSTS THE READS THE GUARD COUNTS (#2102): an owner's write access and a collaborator's write and sight
// each ask the installation's bucket three times through the real access, the token they read with minted by
// the App's JWT, which costs the bucket nothing.
func TestAProofCostsTheReadsTheGuardCounts(t *testing.T) {
	gh := githubForWorkspaces(t, "write")
	access := NewWorkspaceAccess(workspacesConfig(writeTestKey(t)))
	who := alloc.ProvedOwner{User: 583231, Organisation: 9919, Repository: 7777}

	for name, tc := range map[string]struct {
		prove func() error
		reads int32
	}{
		"an owner's write":       {func() error { return access.ProveOwner(t.Context(), "acme/web", who) }, ownerProofReads},
		"a collaborator's write": {func() error { return access.ProveGranteeWriter(t.Context(), "acme/web", who) }, granteeProofReads},
		"a collaborator's sight": {func() error { return access.ProveReader(t.Context(), "acme/web", who) }, granteeProofReads},
	} {
		before := gh.installationReads.Load()
		if err := tc.prove(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := gh.installationReads.Load() - before; got != tc.reads {
			t.Errorf("%s asked the bucket %d times, and the guard counts %d", name, got, tc.reads)
		}
	}
}

// guardAt is a guard whose installation 42 GitHub last said had remaining left until reset.
func guardAt(now time.Time, remaining int64, reset time.Time) *allowanceGuard {
	return newAllowanceGuard(func() time.Time { return now }, 5*time.Minute,
		func(installation int64) (github.RESTBudget, bool) {
			if installation != 42 {
				return github.RESTBudget{}, false
			}

			return github.RESTBudget{Limit: 5000, Remaining: remaining, Reset: reset}, true
		})
}

func owner(id int64) ownerKey {
	return ownerKey{repository: 7, organisation: 8, owner: id, name: "acme/web"}
}

// AN OPEN IS HELD BACK WHILE WHAT IS LEFT WOULD NOT COVER IT AND THE OPEN TERMINALS' RECHECKS UNTIL THE RESET
// (#2102): ten minutes left at a five-minute recheck is four owner proofs a terminal's owner (a half interval
// each), twelve reads; a terminal's open asks one more proof of three.
func TestAnOpenIsHeldBackWhileTheRechecksNeedWhatIsLeft(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	reset := now.Add(10 * time.Minute)

	// 18 for the rechecks (four half intervals, one under way, the terminal's last), 3 for the open: 21 admits.
	if _, _, ok := guardAt(now, 21, reset).admit(42, attachCost(true), &openTerminal{owner: owner(1)}); !ok {
		t.Error("an open the allowance covers was held back")
	}
	if _, _, ok := guardAt(now, 20, reset).admit(42, attachCost(true), &openTerminal{owner: owner(1)}); ok {
		t.Error("an open the allowance does not cover was admitted")
	}

	// A COLLABORATOR'S OPEN ASKS THEIR OWN PROOFS TOO: 18 and 12 for the rechecks, 3 and 12 for the open.
	if _, _, ok := guardAt(now, 44, reset).admit(42, attachCost(false), &openTerminal{owner: owner(1), shared: true}); ok {
		t.Error("a collaborator's open was admitted with less left than its own proofs need")
	}
	if _, _, ok := guardAt(now, 45, reset).admit(42, attachCost(false), &openTerminal{owner: owner(1), shared: true}); !ok {
		t.Error("a collaborator's open the allowance covers was held back")
	}

	// EVERY WINDOW BEGUN IS COUNTED WHOLE, and one at least.
	for _, tc := range []struct {
		left, every time.Duration
		want        int64
	}{{301 * time.Second, 150 * time.Second, 3}, {300 * time.Second, 150 * time.Second, 2}, {0, time.Minute, 1}} {
		if got := windows(tc.left, tc.every); got != tc.want {
			t.Errorf("windows(%v, %v) = %d, want %d", tc.left, tc.every, got, tc.want)
		}
	}

	// A PREFLIGHT ASKS ITS PROOF ALONE, and an open terminal of the same owner costs no more proofs.
	g := guardAt(now, 21, reset)
	done, _, ok := g.admit(42, attachCost(true), &openTerminal{owner: owner(1)})
	if !ok {
		t.Fatal("the first open was held back")
	}
	done(true)
	if got := g.demand(42, 10*time.Minute, &openTerminal{owner: owner(1)}); got != 21 {
		t.Errorf("a second terminal of the same owner asks %d reads with the first, want the first's 15 and 3 for each terminal's last", got)
	}
	if got := g.demand(42, 10*time.Minute, &openTerminal{owner: owner(2)}); got != 36 {
		t.Errorf("a terminal of another owner asks %d reads with the first, want 36", got)
	}
	// A COLLABORATOR'S TERMINAL asks its own proof at every recheck, at most five minutes apart, and once
	// more for the recheck that ends it, which asks their sight after their write.
	if got := g.demand(42, 10*time.Minute, &openTerminal{owner: owner(1), shared: true}); got != 15+3+3+12 {
		t.Errorf("a collaborator's terminal on the same owner asks %d reads with the first, want 33", got)
	}

	// AN INSTALLATION WHOSE ALLOWANCE GITHUB NEVER STATED, OR WHOSE HOUR PASSED, IS NOT KNOWN SHORT.
	if _, _, ok := guardAt(now, 0, reset).admit(43, attachCost(true), nil); !ok {
		t.Error("an installation no answer stated an allowance for was held back")
	}
	if _, _, ok := guardAt(now, 0, now.Add(-time.Second)).admit(42, attachCost(true), nil); !ok {
		t.Error("an allowance whose hour passed held an open back")
	}
}

// WHAT AN OPEN TAKES IS TAKEN ATOMICALLY, AND GIVEN BACK (#2102): of opens at once that the allowance covers
// one of, one is admitted; what it took to ask is given back when it is answered; a terminal handed over keeps
// its rechecks' claim until it ends, and an open that failed keeps none.
func TestAnOpensClaimIsTakenAtOnceAndGivenBack(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	reset := now.Add(10 * time.Minute)
	// One open of owner 1 needs 21 (18 + 3); a second at once, of owner 2, needs 42 with the first's.
	g := guardAt(now, 41, reset)

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		admitted []func(bool)
	)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			done, _, ok := g.admit(42, attachCost(true), &openTerminal{owner: owner(int64(i + 1))})
			if ok {
				mu.Lock()
				admitted = append(admitted, done)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(admitted) != 1 {
		t.Fatalf("%d of eight opens at once were admitted, and the allowance covers one", len(admitted))
	}

	// FAILED, it keeps nothing, and the next is admitted.
	admitted[0](false)
	done, release, ok := g.admit(42, attachCost(true), &openTerminal{owner: owner(9)})
	if !ok {
		t.Fatal("an open after a failed one was held back")
	}
	done(true)
	if held := g.held()[42]; held != 18 {
		t.Errorf("a terminal handed over holds %d reads, want its rechecks' 18", held)
	}
	// ONCE ANSWERED, an open holds only its rechecks: a second owner's open needs 3 and 36 of the 41 left,
	// and a third owner's 3 and 54.
	done, release2, ok := g.admit(42, attachCost(true), &openTerminal{owner: owner(10)})
	if !ok {
		t.Fatal("a second owner's open the allowance covers was held back")
	}
	done(true)
	if _, _, ok := g.admit(42, attachCost(true), &openTerminal{owner: owner(11)}); ok {
		t.Error("an open was admitted while two terminals' rechecks held what was left")
	}

	release()
	release()
	if held := g.held()[42]; held != 18 {
		t.Errorf("after one of two terminals ended the rest hold %d reads, want 18", held)
	}
	release2()
	if held := g.held(); len(held) != 0 {
		t.Errorf("terminals that ended still hold %v", held)
	}
}

// guardedAttach is the attach source over user 1001's running workspace, its repository served by
// installation 42, whose allowance GitHub last said had remaining left for ten minutes, and the proofs asked.
func guardedAttach(t *testing.T, remaining int64, shares []workspace.Share, writers map[int64]bool,
) (*edgeAttach, *[]string, *countingProver) {
	t.Helper()

	streams := &attachStreams{}
	a, _ := anAttach(attachProver{}, streams)
	proofs := &[]string{}
	ws := aRunningPreviewWorkspace()
	a.ops = api.NewWorkspaceOps(attachWorkspaces{ws: ws, shares: shares, writers: writers, proofs: proofs})
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	a.guard = guardAt(now, remaining, now.Add(10*time.Minute))
	a.installationOf = func(string) (int64, bool) { return 42, true }
	asked := &countingProver{}
	a.prover = asked

	return a, proofs, asked
}

// settled fails unless g holds nothing: nothing taken to ask, and no terminal's claim.
func settled(t *testing.T, what string, g *allowanceGuard) {
	t.Helper()

	g.mu.Lock()
	defer g.mu.Unlock()

	if len(g.asking) != 0 || len(g.open) != 0 {
		t.Errorf("after %s the guard still holds %v to ask and %v terminals", what, g.asking, g.open)
	}
}

// AN OPEN THE ALLOWANCE WOULD NOT COVER ASKS GITHUB NOTHING, AND SAYS NOTHING A REFUSAL WOULD NOT (#2102):
// the owner is told GitHub could not be asked; a collaborator, before their own proof is spent, what a person
// past their budget of proofs is told, that the workspace does not exist, since a writers share names anyone;
// someone the workspace is not shared with is told it does not exist, as before; an owner's refusal that
// costs GitHub nothing (no node wire) is said as it was; and a terminal handed over holds its rechecks'
// claim until it ends.
func TestAnOpenTheAllowanceWouldNotCoverAsksGitHubNothing(t *testing.T) {
	t.Parallel()

	a, _, asked := guardedAttach(t, 20, nil, nil)
	if _, refused := a.Open(t.Context(), theOwner(t), previewWS); refused != refuseAttachUnproved || len(asked.owners) != 0 {
		t.Errorf("an owner's open the allowance does not cover answered %v after %d proofs, want %v and none",
			refused, len(asked.owners), refuseAttachUnproved)
	}
	if refused := a.Check(t.Context(), theOwner(t), previewWS); refused != nil {
		t.Errorf("a preflight the allowance covers (its proof alone) was refused: %v", refused)
	}
	settled(t, "a preflight", a.guard)

	// A REFUSAL PAST THE GUARD GIVES BACK WHAT IT TOOK: a viewer is held to the allowance and then refused.
	v, _, _ := guardedAttach(t, 100, hubotShare(workspace.RoleViewer), nil)
	if _, refused := v.Open(t.Context(), hubotGrant(t), previewWS); refused == nil {
		t.Error("a viewer's open was not refused")
	}
	settled(t, "a viewer's refused open", v.guard)

	c, proofs, asked := guardedAttach(t, 14, hubotShare(workspace.RoleCollaborator), map[int64]bool{2002: true})
	if _, refused := c.Open(t.Context(), hubotGrant(t), previewWS); refused != api.RefuseUnasked ||
		len(*proofs) != 0 || len(asked.owners) != 0 {
		t.Errorf("a collaborator's open the allowance does not cover answered %v after %v and %d owner proofs",
			refused, *proofs, len(asked.owners))
	}

	// A WRITERS SHARE NAMES EVERYONE, so a held-back open through it says what a stranger hears.
	writers := []workspace.Share{{WorkspaceID: previewWS, Kind: workspace.GranteeWriters, Role: workspace.RoleCollaborator,
		GrantID: "w1"}}
	w, _, _ := guardedAttach(t, 0, writers, nil)
	if _, refused := w.Open(t.Context(), strangerGrant(t), previewWS); refused != api.RefuseUnasked {
		t.Errorf("a held-back open through a writers share answered %v, want %v", refused, api.RefuseUnasked)
	}
	if refused := w.Check(t.Context(), strangerGrant(t), previewWS); refused != api.RefuseUnasked {
		t.Errorf("a held-back preflight through a writers share answered %v, want %v", refused, api.RefuseUnasked)
	}

	nowire, _, _ := guardedAttach(t, 0, nil, nil)
	nowire.plane = nil
	if _, refused := nowire.Open(t.Context(), theOwner(t), previewWS); refused != refuseAttachNoWire {
		t.Errorf("an owner's open with no node wire and no allowance answered %v, want %v", refused, refuseAttachNoWire)
	}
	settled(t, "an owner's open with no node wire", nowire.guard)

	stranger, _, asked := guardedAttach(t, 0, nil, nil)
	// A STRANGER NEVER REACHES THE GUARD: it reads no allowance for them.
	var read atomic.Int32
	stated := stranger.guard.stated
	stranger.guard.stated = func(installation int64) (github.RESTBudget, bool) {
		read.Add(1)

		return stated(installation)
	}
	defer func() {
		if n := read.Load(); n != 0 {
			t.Errorf("a stranger's open read the allowance %d times", n)
		}
	}()
	if _, refused := stranger.Open(t.Context(), strangerGrant(t), previewWS); refused == nil ||
		refused.Status != http.StatusNotFound || len(asked.owners) != 0 {
		t.Errorf("a stranger's open answered %v after %d proofs, want the workspace unknown", refused, len(asked.owners))
	}

	open, _, _ := guardedAttach(t, 21, nil, nil)
	att, refused := open.Open(t.Context(), theOwner(t), previewWS)
	if refused != nil {
		t.Fatalf("an open the allowance covers was refused: %v", refused)
	}
	if held := open.guard.held()[42]; held != 18 {
		t.Errorf("an open terminal holds %d reads, want its rechecks' 18", held)
	}
	open.guard.mu.Lock()
	asking := len(open.guard.asking)
	open.guard.mu.Unlock()
	if asking != 0 {
		t.Errorf("an open terminal still holds what its open took to ask")
	}
	att.Abort()
	att.End()
	if held := open.guard.held(); len(held) != 0 {
		t.Errorf("an ended terminal still holds %v", held)
	}
}

// AN OPERATOR SEES A WORKSPACES INSTALLATION'S ALLOWANCE BEFORE ANYTHING IS REFUSED (#2102): what the last
// answer to the App's proof stated, read through the real access, and what open terminals hold of it.
func TestTheWorkspacesAllowanceAndWhatTerminalsHoldAreServed(t *testing.T) {
	gh := githubForWorkspaces(t, "write")
	access := NewWorkspaceAccess(workspacesConfig(writeTestKey(t)))
	access.allowances = github.NewAllowances()
	if err := access.ProveOwner(t.Context(), "acme/web",
		alloc.ProvedOwner{User: 583231, Organisation: 9919, Repository: 7777}); err != nil {
		t.Fatalf("ProveOwner: %v", err)
	}

	now := time.Now()
	g := newAllowanceGuard(func() time.Time { return now }, 5*time.Minute,
		func(installation int64) (github.RESTBudget, bool) {
			return access.allowances.Of(GitHubAPIBase, installation)
		})
	done, release, ok := g.admit(888, attachCost(true), &openTerminal{owner: owner(1)})
	if !ok {
		t.Fatal("an open the allowance covers was held back")
	}
	done(true)
	t.Cleanup(release)

	snap, err := githubSnapshot(nil, access.allowances, func() *allowanceGuard { return g })(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	value := func(family string) (float64, bool) {
		for _, s := range snap[family] {
			if len(s.Labels) == 1 && s.Labels[0] == "888" {
				return s.Value, true
			}
		}

		return 0, false
	}
	left := float64(5000 - gh.installationReads.Load())
	wantHeld := float64(ownerProofReads * (windows(githubReset.Sub(now), 150*time.Second) + 2))
	for family, want := range map[string]float64{
		familyGitHubRESTRemaining:     left,
		familyGitHubRESTLimit:         5000,
		familyGitHubRESTReset:         float64(githubReset.Unix()),
		familyWorkspacesTerminalReads: wantHeld,
	} {
		if got, ok := value(family); !ok || got != want {
			t.Errorf("%s{installation=\"888\"} = %v (%t), want %v", family, got, ok, want)
		}
	}

	// AN INSTALLATION NOTHING STATED IS LEFT OUT, never served as an allowance of zero.
	empty, err := githubSnapshot(nil, github.NewAllowances(), func() *allowanceGuard { return nil })(t.Context())
	if err != nil || len(empty) != 0 {
		t.Errorf("with no allowance stated the snapshot is %v, %v", empty, err)
	}
}

// THE EDGE'S ATTACH IS GUARDED BY THE CONFIGURED INSTALLATION'S ALLOWANCE (#2102): ServeEdge builds it
// guardedBy the process's record, and an attach so guarded holds back an open on a repository the
// configuration's workspaces App serves, by that App's installation, and asks nothing of one it does not.
func TestTheEdgesAttachIsGuardedByTheConfiguredInstallation(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("edge.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "recheck: e.Recheck()}).guardedBy(cfg, workspacesAllowances)") ||
		!strings.Contains(string(src), "&ServingEdge{addr: ln.Addr(), guard: attach.guard}") ||
		!strings.Contains(string(src), "cp.workspacesGuard.store(served.guard)") {
		t.Error("ServeEdge does not build its attach guarded by the process's record, or serves no guard's metric")
	}

	cfg := workspacesConfig(writeTestKey(t))
	if NewWorkspaceAccess(cfg).allowances != workspacesAllowances {
		t.Error("a workspaces access counts into a record of its own, not the process's")
	}
	installation, ok := workspacesInstallation(cfg, "acme/web")
	if !ok || installation != 888 {
		t.Fatalf("acme/web is served by installation %d (%t), want 888", installation, ok)
	}

	a, _ := anAttach(attachProver{}, &attachStreams{})
	a.recheck = 7 * time.Minute
	a.guardedBy(cfg, github.NewAllowances())
	if a.guard.recheck != 7*time.Minute {
		t.Errorf("the guard counts rechecks every %v, and the attach rechecks every %v", a.guard.recheck, a.recheck)
	}
	if got, ok := a.installationOf("acme/web"); !ok || got != 888 {
		t.Errorf("the guarded attach names installation %d (%t) for acme/web, want 888", got, ok)
	}
	if _, ok := a.installationOf("elsewhere/web"); ok {
		t.Error("the guarded attach names an installation for a repository no workspaces App serves")
	}
}

// RECHECKS OF ONE OWNER AT ONCE ASK ONE PROOF (#2102), as the guard counts them: each joins the proof under
// way and takes its yes; a no, or a yes under a generation a no or a sign-out moved past, answers its own
// caller alone, and its joiners ask again, one leading and the rest joining it. An open never joins.
func TestRechecksOfOneOwnerAtOnceAskOneProof(t *testing.T) {
	t.Parallel()

	ws := workspace.Workspace{ID: "w", Repository: "acme/web", RepositoryID: 7, OrganisationID: 8, OwnerID: 1001}

	for name, tc := range map[string]struct {
		first *api.Refusal
		reuse bool
		asks  int32
		// always is GitHub answering every proof as the first.
		always bool
	}{
		"a yes":          {first: nil, reuse: true, asks: 1},
		"a no":           {first: refuseAttachUnproved, reuse: true, asks: 2},
		"opens, joining": {first: nil, reuse: false, asks: 4},
		"every no":       {first: refuseAttachUnproved, reuse: true, asks: 4, always: true},
	} {
		synctest.Test(t, func(t *testing.T) {
			p := newOwnerProofs(time.Now)
			gate := make(chan struct{})
			var asks atomic.Int32
			ask := func(context.Context) *api.Refusal {
				if asks.Add(1) == 1 {
					<-gate

					return tc.first
				}
				if tc.always {
					return tc.first
				}

				return nil
			}

			var wg sync.WaitGroup
			answers := make([]*api.Refusal, 4)
			wg.Go(func() { answers[0] = p.prove(t.Context(), ws, tc.reuse, time.Minute, ask) })
			synctest.Wait()
			for i := 1; i < 4; i++ {
				wg.Go(func() { answers[i] = p.prove(t.Context(), ws, tc.reuse, time.Minute, ask) })
			}
			synctest.Wait()
			close(gate)
			wg.Wait()

			if got := asks.Load(); got != tc.asks {
				t.Errorf("%s: four proofs at once asked GitHub %d times, want %d", name, got, tc.asks)
			}
			if answers[0] != tc.first {
				t.Errorf("%s: the proof that asked answered %v, want %v", name, answers[0], tc.first)
			}
			for i, a := range answers[1:] {
				if tc.always && a != tc.first || !tc.always && a != nil {
					t.Errorf("%s: joiner %d answered %v", name, i+1, a)
				}
			}

			// WHAT FOUR TERMINALS OF ONE OWNER ASKED IS WITHIN WHAT THE GUARD HOLDS FOR THEM, with less than
			// half an interval left.
			g := guardAt(time.Now(), 0, time.Now())
			terms := map[*openTerminal]struct{}{}
			for range 4 {
				terms[&openTerminal{owner: owner(1)}] = struct{}{}
			}
			g.open[42] = terms
			if spent, held := int64(asks.Load())*ownerProofReads, g.demand(42, 100*time.Second, nil); spent > held {
				t.Errorf("%s: four rechecks asked %d reads, and the guard holds %d for them", name, spent, held)
			}
		})
	}

	// A PROOF THAT PANICKED STILL LANDS, and its joiner asks for itself rather than waiting on it.
	synctest.Test(t, func(t *testing.T) {
		p := newOwnerProofs(time.Now)
		gate := make(chan struct{})
		got := &answers{}
		defer got.allYes(t)
		var asks atomic.Int32
		ask := func(context.Context) *api.Refusal {
			if asks.Add(1) == 1 {
				<-gate
				panic("the proof failed")
			}

			return proofYes
		}

		var wg sync.WaitGroup
		wg.Go(func() {
			defer func() {
				if recover() == nil {
					t.Error("the proof that panicked answered")
				}
			}()
			got.of(p.prove(t.Context(), ws, true, time.Minute, ask))
		})
		synctest.Wait()
		joined := refuseAttachUnproved
		wg.Go(func() { joined = p.prove(t.Context(), ws, true, time.Minute, ask) })
		synctest.Wait()
		close(gate)
		wg.Wait()

		if joined != nil || asks.Load() != 2 {
			t.Errorf("a joiner of a proof that panicked answered %v after %d asks, want a yes of its own", joined,
				asks.Load())
		}
	})

	// A JOINER WHOSE PROOF ANSWERED YES ACROSS A SIGN-OUT asks for itself.
	synctest.Test(t, func(t *testing.T) {
		p := newOwnerProofs(time.Now)
		gate := make(chan struct{})
		got := &answers{}
		defer got.allYes(t)
		var asks atomic.Int32
		ask := func(context.Context) *api.Refusal {
			if asks.Add(1) == 1 {
				<-gate
			}

			return proofYes
		}

		var wg sync.WaitGroup
		wg.Go(func() { got.of(p.prove(t.Context(), ws, true, time.Minute, ask)) })
		synctest.Wait()
		wg.Go(func() { got.of(p.prove(t.Context(), ws, true, time.Minute, ask)) })
		synctest.Wait()
		p.forget([]int64{1001})
		close(gate)
		wg.Wait()

		if got := asks.Load(); got != 2 {
			t.Errorf("a joiner across a sign-out asked GitHub %d times in all, want 2", got)
		}
	})
}

// A RECHECK JOINS ONLY WHAT IT COULD HAVE REUSED (#2102): rechecks that begin together, before any of them
// has asked, ask once; one that begins past its own window after the proof under way was asked asks for
// itself; and one whose own recheck ends while it waits answers could-not-tell without asking, leaving the
// proof it waited on to be kept.
func TestARecheckJoinsOnlyAProofItCouldReuse(t *testing.T) {
	t.Parallel()

	ws := workspace.Workspace{ID: "w", Repository: "acme/web", RepositoryID: 7, OrganisationID: 8, OwnerID: 1001}

	synctest.Test(t, func(t *testing.T) {
		p := newOwnerProofs(time.Now)
		gate := make(chan struct{})
		got := &answers{}
		defer got.allYes(t)
		var asks atomic.Int32
		ask := func(context.Context) *api.Refusal {
			asks.Add(1)
			<-gate

			return proofYes
		}

		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() { got.of(p.prove(t.Context(), ws, true, time.Minute, ask)) })
		}
		synctest.Wait()
		close(gate)
		wg.Wait()
		if got := asks.Load(); got != 1 {
			t.Errorf("four rechecks begun together asked GitHub %d times, want 1", got)
		}
	})

	synctest.Test(t, func(t *testing.T) {
		p := newOwnerProofs(time.Now)
		gate := make(chan struct{})
		got := &answers{}
		defer got.allYes(t)
		var asks atomic.Int32
		ask := func(context.Context) *api.Refusal {
			if asks.Add(1) == 1 {
				<-gate
			}

			return proofYes
		}

		var wg sync.WaitGroup
		wg.Go(func() { got.of(p.prove(t.Context(), ws, true, 15*time.Second, ask)) })
		synctest.Wait()
		time.Sleep(16 * time.Second)
		late := refuseAttachUnproved
		wg.Go(func() { late = p.prove(t.Context(), ws, true, 15*time.Second, ask) })
		synctest.Wait()
		close(gate)
		wg.Wait()
		if got := asks.Load(); got != 2 || late != nil {
			t.Errorf("a recheck past its window after the proof under way asked answered %v after %d asks, "+
				"want a yes of its own", late, got)
		}
	})

	synctest.Test(t, func(t *testing.T) {
		p := newOwnerProofs(time.Now)
		gate := make(chan struct{})
		got := &answers{}
		defer got.allYes(t)
		var asks atomic.Int32
		ask := func(context.Context) *api.Refusal {
			asks.Add(1)
			<-gate

			return proofYes
		}

		var wg sync.WaitGroup
		wg.Go(func() { got.of(p.prove(t.Context(), ws, true, time.Minute, ask)) })
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		var ended *api.Refusal
		wg.Go(func() { ended = p.prove(ctx, ws, true, time.Minute, ask) })
		synctest.Wait()
		// ENDED AS ITS PROOF LANDS: whichever it sees first, it takes nothing.
		cancel()
		close(gate)
		wg.Wait()

		if ended != refuseAttachUnproved || asks.Load() != 1 {
			t.Errorf("a recheck that ended while it waited answered %v after %d asks, want %v and one ask",
				ended, asks.Load(), refuseAttachUnproved)
		}
		if refused := p.prove(t.Context(), ws, true, time.Minute, ask); refused != nil || asks.Load() != 1 {
			t.Errorf("the yes a recheck that ended waited on was not kept: %v after %d asks", refused, asks.Load())
		}
	})
}

// A PANIC PAST THE API'S DECISION GIVES BACK WHAT ADMISSION TOOK (#2102): the owner's proof panics in an open
// and a preflight, and once each is recovered the guard holds nothing.
func TestAPanicInAdmissionGivesItsHoldBack(t *testing.T) {
	t.Parallel()

	for _, opening := range []bool{true, false} {
		a, _, _ := guardedAttach(t, 100, nil, nil)
		a.prover = panickingProver{}
		func() {
			defer func() {
				if recover() == nil {
					t.Error("admission past a panicking proof did not panic")
				}
			}()
			var refused *api.Refusal
			if opening {
				_, refused = a.Open(t.Context(), theOwner(t), previewWS)
			} else {
				refused = a.Check(t.Context(), theOwner(t), previewWS)
			}
			t.Errorf("admission answered %v past a panicking proof", refused)
		}()
		settled(t, "a panic in admission", a.guard)
	}
}

// panickingProver panics at every proof.
type panickingProver struct{}

func (panickingProver) ProveOwner(context.Context, workspace.Workspace, string) error {
	panic("the proof failed")
}

// proofYes is GitHub's yes, as a proof's ask answers it.
var proofYes *api.Refusal

// answers is what the proofs a test ran answered.
type answers struct {
	mu  sync.Mutex
	got []*api.Refusal
}

func (a *answers) of(refused *api.Refusal) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.got = append(a.got, refused)
}

// allYes fails unless every proof recorded answered yes.
func (a *answers) allYes(t *testing.T) {
	t.Helper()

	a.mu.Lock()
	defer a.mu.Unlock()

	for i, refused := range a.got {
		if refused != nil {
			t.Errorf("proof %d answered %v, want a yes", i, refused)
		}
	}
}

// A RECHECK WHOSE OWN END RACES ITS PROOF'S LANDING TAKES NOTHING (#2102): its proof landed with a yes, and
// its context ended, both before it looks; whichever select sees first, it answers ended, every time.
func TestAnEndedRecheckTakesNothingFromALandedProof(t *testing.T) {
	t.Parallel()

	p := newOwnerProofs(time.Now)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	for range 64 {
		f := &ownerFlight{done: make(chan struct{}), generation: p.generation, yes: true}
		close(f.done)
		if got := p.joined(ctx, f); got != joinedEnded {
			t.Fatalf("an ended recheck whose proof landed yes learnt %d, want it ended (%d)", got, joinedEnded)
		}
	}
}

// statedAccount is a runner App's client that GitHub last stated b to.
type statedAccount struct{ b github.RESTBudget }

func (a statedAccount) RESTBudget() (github.RESTBudget, bool) { return a.b, true }

func (statedAccount) ObserveREST(github.RESTObserver) {}

// AN INSTALLATION A RUNNER APP AND THE WORKSPACES APP SHARE IS SERVED ONCE, BY THE ONE MERGE RULE (#2102):
// the lowest remaining of the hour until its latest reset, whichever client stated which.
func TestAnInstallationBothAppsShareIsServedMerged(t *testing.T) {
	gh := githubForWorkspaces(t, "write")
	access := NewWorkspaceAccess(workspacesConfig(writeTestKey(t)))
	access.allowances = github.NewAllowances()
	if err := access.ProveOwner(t.Context(), "acme/web",
		alloc.ProvedOwner{User: 583231, Organisation: 9919, Repository: 7777}); err != nil {
		t.Fatalf("ProveOwner: %v", err)
	}
	left := float64(5000 - gh.installationReads.Load())
	reset := githubReset.Add(time.Second)
	runner := []restAccount{{installation: "888",
		account: statedAccount{github.RESTBudget{Limit: 5000, Remaining: 4999, Reset: reset}}}}

	snap, err := githubSnapshot(runner, access.allowances, func() *allowanceGuard { return nil })(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	remaining, resets := snap[familyGitHubRESTRemaining], snap[familyGitHubRESTReset]
	if len(remaining) != 1 || remaining[0].Value != left || len(resets) != 1 || resets[0].Value != float64(reset.Unix()) {
		t.Errorf("installation 888 is served as %v left until %v, want one series, %v until %d", remaining, resets,
			left, reset.Unix())
	}
}
