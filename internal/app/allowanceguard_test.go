package app

import (
	"net/http"
	"sync"
	"testing"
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

	// 12 for the rechecks, 3 for the open: 15 admits, 14 does not.
	if _, _, ok := guardAt(now, 15, reset).admit(42, attachCost(true), &openTerminal{owner: owner(1)}); !ok {
		t.Error("an open the allowance covers was held back")
	}
	if _, _, ok := guardAt(now, 14, reset).admit(42, attachCost(true), &openTerminal{owner: owner(1)}); ok {
		t.Error("an open the allowance does not cover was admitted")
	}

	// A PREFLIGHT ASKS ITS PROOF ALONE, and an open terminal of the same owner costs no more proofs.
	g := guardAt(now, 15, reset)
	done, _, ok := g.admit(42, attachCost(true), &openTerminal{owner: owner(1)})
	if !ok {
		t.Fatal("the first open was held back")
	}
	done(true)
	if got := g.demand(42, 10*time.Minute, &openTerminal{owner: owner(1)}); got != 12 {
		t.Errorf("a second terminal of the same owner asks %d reads with the first, want the first's 12", got)
	}
	if got := g.demand(42, 10*time.Minute, &openTerminal{owner: owner(2)}); got != 24 {
		t.Errorf("a terminal of another owner asks %d reads with the first, want 24", got)
	}
	// A COLLABORATOR'S TERMINAL asks its own proof at every recheck, at most five minutes apart.
	if got := g.demand(42, 10*time.Minute, &openTerminal{owner: owner(1), shared: true}); got != 12+6 {
		t.Errorf("a collaborator's terminal on the same owner asks %d reads with the first, want 18", got)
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
	// One open of owner 1 needs 15 (12 + 3); a second at once, of owner 2, needs 30 with the first's.
	g := guardAt(now, 29, reset)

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
	if held := g.held()[42]; held != 12 {
		t.Errorf("a terminal handed over holds %d reads, want its rechecks' 12", held)
	}
	// ONCE ANSWERED, an open holds only its rechecks: a second owner's open needs 3 and 24 of the 29 left,
	// and a third owner's 3 and 36.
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
	if held := g.held()[42]; held != 12 {
		t.Errorf("after one of two terminals ended the rest hold %d reads, want 12", held)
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

// AN OPEN THE ALLOWANCE WOULD NOT COVER ASKS GITHUB NOTHING, AND SAYS WHAT GITHUB NOT ANSWERING SAYS (#2102):
// the owner is told GitHub could not be asked, a collaborator what they are told when GitHub could not be
// asked whether they may see it, before their own proof is spent; someone the workspace is not shared with is
// told it does not exist, as before; and a terminal handed over holds its rechecks' claim until it ends.
func TestAnOpenTheAllowanceWouldNotCoverAsksGitHubNothing(t *testing.T) {
	t.Parallel()

	a, _, asked := guardedAttach(t, 14, nil, nil)
	if _, refused := a.Open(t.Context(), theOwner(t), previewWS); refused != refuseAttachUnproved || len(asked.owners) != 0 {
		t.Errorf("an owner's open the allowance does not cover answered %v after %d proofs, want %v and none",
			refused, len(asked.owners), refuseAttachUnproved)
	}
	if refused := a.Check(t.Context(), theOwner(t), previewWS); refused != nil {
		t.Errorf("a preflight the allowance covers (its proof alone) was refused: %v", refused)
	}

	c, proofs, asked := guardedAttach(t, 14, hubotShare(workspace.RoleCollaborator), map[int64]bool{2002: true})
	if _, refused := c.Open(t.Context(), hubotGrant(t), previewWS); refused != api.RefuseGranteeUnproved ||
		len(*proofs) != 0 || len(asked.owners) != 0 {
		t.Errorf("a collaborator's open the allowance does not cover answered %v after %v and %d owner proofs",
			refused, *proofs, len(asked.owners))
	}

	stranger, _, asked := guardedAttach(t, 0, nil, nil)
	if _, refused := stranger.Open(t.Context(), strangerGrant(t), previewWS); refused == nil ||
		refused.Status != http.StatusNotFound || len(asked.owners) != 0 {
		t.Errorf("a stranger's open answered %v after %d proofs, want the workspace unknown", refused, len(asked.owners))
	}

	open, _, _ := guardedAttach(t, 15, nil, nil)
	att, refused := open.Open(t.Context(), theOwner(t), previewWS)
	if refused != nil {
		t.Fatalf("an open the allowance covers was refused: %v", refused)
	}
	if held := open.guard.held()[42]; held != 12 {
		t.Errorf("an open terminal holds %d reads, want its rechecks' 12", held)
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
	wantHeld := float64(ownerProofReads * windows(githubReset.Sub(now), 150*time.Second))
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
