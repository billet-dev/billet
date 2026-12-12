package app

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
)

type fakeMemberships struct{ m github.Membership }

func (f fakeMemberships) OrgMembership(context.Context, github.UserToken, string) (github.Membership, error) {
	return f.m, nil
}

// AN OWNER COUNTS ONLY FOR THE ORGANISATION THE DEPLOYMENT SERVES (#519 phase 5d): GitHub's id for
// the organisation it answered must be the account the deployment's own installations prove is
// at the login, so one that took a served login after it was given up is could-not-tell; a proof
// that fails is could-not-tell too, a member needs none, and a proof is kept an hour.
func TestAnOwnerCountsOnlyForTheOrganisationServed(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 11, 22, 0, 0, 0, time.UTC)
	proofs := 0
	var proveErr error
	roles := func(m github.Membership) *edgeOrgRoles {
		return &edgeOrgRoles{members: fakeMemberships{m: m}, now: func() time.Time { return now },
			proved: map[string]orgProof{}, flying: map[string]*orgProofCall{},
			prove: func(_ context.Context, login string) (github.Account, error) {
				proofs++
				if proveErr != nil {
					return github.Account{}, proveErr
				}

				return github.Account{ID: 42, Login: login}, nil
			}}
	}
	tok := github.UserToken{Access: "gho_person"}

	owner := roles(github.Membership{Role: github.OrgAdmin, OrgID: 42})
	if role, err := owner.OrgRoleOf(t.Context(), tok, "Acme"); err != nil || role != github.OrgAdmin || proofs != 1 {
		t.Fatalf("the served organisation's owner: %d, %v, %d proofs; want an owner, proved once", role, err, proofs)
	}
	if role, err := owner.OrgRoleOf(t.Context(), tok, "acme"); err != nil || role != github.OrgAdmin || proofs != 1 {
		t.Errorf("asked again within the hour: %d, %v, %d proofs; want the proof kept", role, err, proofs)
	}
	now = now.Add(time.Hour)
	if _, err := owner.OrgRoleOf(t.Context(), tok, "acme"); err != nil || proofs != 2 {
		t.Errorf("asked an hour later: %v, %d proofs; want it proved again", err, proofs)
	}

	taken := roles(github.Membership{Role: github.OrgAdmin, OrgID: 43})
	if role, err := taken.OrgRoleOf(t.Context(), tok, "acme"); err == nil || role != github.OrgRoleUnknown {
		t.Errorf("an owner of an organisation that took the login: %d, %v; want could-not-tell", role, err)
	}

	proveErr = errors.New("the installation could not be read")
	failing := roles(github.Membership{Role: github.OrgAdmin, OrgID: 42})
	if role, err := failing.OrgRoleOf(t.Context(), tok, "acme"); err == nil || role != github.OrgRoleUnknown {
		t.Errorf("an owner whose organisation could not be proved: %d, %v; want could-not-tell", role, err)
	}
	// A FAILED PROOF IS ANSWERED AGAIN for its backoff, not made again at every recheck.
	failed := proofs
	if _, err := failing.OrgRoleOf(t.Context(), tok, "acme"); err == nil || proofs != failed {
		t.Errorf("within the backoff: %v, %d proofs; want could-not-tell, nothing proved again", err, proofs-failed)
	}
	now = now.Add(time.Minute)
	if _, err := failing.OrgRoleOf(t.Context(), tok, "acme"); err == nil || proofs != failed+1 {
		t.Errorf("after the backoff: %v, %d proofs; want it proved again", err, proofs-failed)
	}
	proveErr = nil

	// A LOGIN OUT OF ASCII is refused before anything is asked.
	if role, err := owner.OrgRoleOf(t.Context(), tok, "\u212acme"); err == nil || role != github.OrgRoleUnknown {
		t.Errorf("a login out of ASCII: %d, %v; want could-not-tell", role, err)
	}

	before := proofs
	if role, err := roles(github.Membership{Role: github.OrgMember, OrgID: 43}).OrgRoleOf(t.Context(), tok,
		"acme"); err != nil || role != github.OrgMember || proofs != before {
		t.Errorf("a member: %d, %v, %d proofs; want a member, nothing proved", role, err, proofs-before)
	}
	if role, err := roles(github.Membership{Role: github.OrgNotMember}).OrgRoleOf(t.Context(), tok,
		"acme"); err != nil || role != github.OrgNotMember || proofs != before {
		t.Errorf("not a member: %d, %v, %d proofs; want not a member, nothing proved", role, err, proofs-before)
	}
}

// ONLY A TARGET SERVING THE WHOLE ORGANISATION PROVES IT (#519 phase 5d): an installation on one of
// its repositories never does, and a login out of ASCII matches nothing.
func TestOnlyAWholeOrganisationsTargetProvesIt(t *testing.T) {
	t.Parallel()

	targets := []config.GitHubTarget{{Name: "web", Repository: "acme/web"}, {Name: "acme", Org: "Acme"},
		{Name: "globex", Org: "globex"}}
	if got := wholeOrganisationTargets(targets, "acme"); len(got) != 1 || got[0].Name != "acme" {
		t.Errorf("acme's targets: %+v; want the whole organisation's alone", got)
	}
	if got := wholeOrganisationTargets(targets[:1], "acme"); len(got) != 0 {
		t.Errorf("a repository's target alone: %+v; want none", got)
	}
	// A CONFIGURED LOGIN OUT OF ASCII matches nothing, though strings.EqualFold folds the Kelvin
	// sign to the k it is asked for.
	if got := wholeOrganisationTargets([]config.GitHubTarget{{Name: "k", Org: "\u212acme"}}, "kcme"); len(got) != 0 {
		t.Errorf("a configured login out of ASCII: %+v; want none", got)
	}

	// THE PROOF IS ASKED OF THE WHOLE ORGANISATION'S TARGETS ALONE, out of a configuration with both.
	mixed := &config.Config{Targets: []config.GitHubConfig{{Name: "web", Repository: "acme/web"},
		{Name: "acme", Org: "acme"}}}
	var asked []string
	_, err := proveWholeOrganisation(t.Context(), mixed, "acme", func(_ context.Context, _ *config.Config, _ string,
		targets []config.GitHubTarget,
	) (github.Account, error) {
		for _, tg := range targets {
			asked = append(asked, tg.Name)
		}

		return github.Account{ID: 42}, nil
	})
	if err != nil || len(asked) != 1 || asked[0] != "acme" {
		t.Errorf("proved through %v (%v); want acme's whole organisation alone", asked, err)
	}

	// THE EDGE'S READER PROVES BY THAT SELECTION: a deployment serving acme by one repository alone
	// has no target to prove acme with, and asks nothing.
	cfg := &config.Config{Targets: []config.GitHubConfig{{Name: "web",
		Repository: "acme/web"}}}
	_, err = newEdgeOrgRoles(cfg, fakeMemberships{}).prove(t.Context(), "acme")
	if err == nil || !strings.Contains(err.Error(), "no target serves the organisation acme whole") {
		t.Errorf("acme served by a repository alone: %v; want no whole organisation's target", err)
	}
}

// ONE PROOF A LOGIN AT A TIME (#519 phase 5d): callers that ask while it runs wait on it, one that
// gives up fails nobody, and a proof that fails slowly is dated when it ends, so it is answered
// again for its whole backoff.
func TestOneProofALoginAtATime(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		failed := errors.New("the installation could not be read")
		entered, release := make(chan struct{}, 2), make(chan struct{})
		var proofs atomic.Int32
		o := &edgeOrgRoles{members: fakeMemberships{m: github.Membership{Role: github.OrgAdmin, OrgID: 42}},
			now: time.Now, proved: map[string]orgProof{}, flying: map[string]*orgProofCall{},
			prove: func(_ context.Context, login string) (github.Account, error) {
				proofs.Add(1)
				entered <- struct{}{}
				<-release
				time.Sleep(20 * time.Second)

				return github.Account{}, failed
			}}
		tok := github.UserToken{Access: "gho_person"}

		// THE CALLER THAT GIVES UP BEGINS THE PROOF, so its leaving is what would end it.
		gaveUp, cancel := context.WithCancel(t.Context())
		left := make(chan error, 1)
		go func() {
			_, err := o.OrgRoleOf(gaveUp, tok, "acme")
			left <- err
		}()
		<-entered
		waited := make(chan error, 1)
		go func() {
			_, err := o.OrgRoleOf(t.Context(), tok, "acme")
			waited <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-left; !errors.Is(err, context.Canceled) {
			t.Errorf("a caller that gave up: %v, want its own context's end", err)
		}

		close(release)
		if err := <-waited; !errors.Is(err, failed) || proofs.Load() != 1 {
			t.Errorf("a caller that waited: %v, %d proofs; want the one proof's own failure", err, proofs.Load())
		}

		// FIFTY SECONDS AFTER THE FAILURE, which took twenty: still within its backoff.
		time.Sleep(50 * time.Second)
		if _, err := o.OrgRoleOf(t.Context(), tok, "acme"); !errors.Is(err, failed) || proofs.Load() != 1 {
			t.Errorf("within the backoff of a slow failure: %v, %d proofs; want it answered again", err,
				proofs.Load())
		}
	})
}

// A PROOF THAT NEVER RETURNS IS ENDED AT ITS BOUND (#519 phase 5d), answered as could-not-tell,
// and its login is proved again once the backoff passes rather than held by it for good.
func TestAProofThatNeverReturnsIsEndedAtItsBound(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		stuck := make(chan struct{})
		defer close(stuck)
		var proofs atomic.Int32
		o := &edgeOrgRoles{members: fakeMemberships{m: github.Membership{Role: github.OrgAdmin, OrgID: 42}},
			now: time.Now, proved: map[string]orgProof{}, flying: map[string]*orgProofCall{},
			prove: func(context.Context, string) (github.Account, error) {
				proofs.Add(1)
				<-stuck

				return github.Account{ID: 42}, nil
			}}
		tok := github.UserToken{Access: "gho_person"}

		if _, err := o.OrgRoleOf(t.Context(), tok, "acme"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a proof that never returned: %v, want its bound's end", err)
		}
		time.Sleep(orgProofBackoff)
		if _, err := o.OrgRoleOf(t.Context(), tok, "acme"); !errors.Is(err, context.DeadlineExceeded) ||
			proofs.Load() != 2 {
			t.Errorf("after the backoff: %v, %d proofs; want a second proof, ended at its bound", err, proofs.Load())
		}
	})
}

// A PROOF THAT ANSWERS AT ITS BOUND IS NOT KEPT (#519 phase 5d): an account that arrived as the
// bound passed is answered as could-not-tell, never kept for an hour.
func TestAProofThatAnswersAtItsBoundIsNotKept(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		o := &edgeOrgRoles{members: fakeMemberships{m: github.Membership{Role: github.OrgAdmin, OrgID: 42}},
			now: time.Now, proved: map[string]orgProof{}, flying: map[string]*orgProofCall{},
			prove: func(ctx context.Context, _ string) (github.Account, error) {
				<-ctx.Done()

				return github.Account{ID: 42}, nil
			}}

		if _, err := o.OrgRoleOf(t.Context(), github.UserToken{Access: "gho_person"}, "acme"); !errors.Is(err,
			context.DeadlineExceeded) {
			t.Errorf("an account that arrived at the bound: %v, want its bound's end", err)
		}
		if p := o.proved["acme"]; p.err == nil || p.id != 0 {
			t.Errorf("kept %+v; want the bound's failure, no account", p)
		}
	})
}
