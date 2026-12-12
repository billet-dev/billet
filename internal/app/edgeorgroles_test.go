package app

import (
	"context"
	"errors"
	"testing"
	"time"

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
