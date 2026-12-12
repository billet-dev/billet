package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// OrgRole is what GitHub says of a person in one organisation.
type OrgRole int

// The roles OrgMembership answers. The zero value is none of them, which nothing reads as a role.
const (
	// OrgRoleUnknown is no answer.
	OrgRoleUnknown OrgRole = iota
	// OrgNotMember is GitHub saying the person is not an active member: not found, or a
	// membership still pending.
	OrgNotMember
	// OrgMember is an active member who is not an owner.
	OrgMember
	// OrgAdmin is an active owner of the organisation.
	OrgAdmin
)

// Membership is a person's role in an organisation and, for an active one, GitHub's id for the
// organisation GitHub answered for, which a caller holds to the account it serves: a login can be
// given up and taken by another organisation.
type Membership struct {
	Role  OrgRole
	OrgID int64
}

// OrgMembership is the person's membership of org, read with their own token: GET
// /user/memberships/orgs/{org}, which needs the sign-in App's organisation permission "Members:
// read" (#519 phase 5d).
//
// THREE ANSWERS, NEVER TWO: a 200 naming the organisation by its login and a positive id, a
// state and a role answers active admin, active member, or (pending) not a member; a 404 is not
// a member; a token GitHub refuses is ErrSignInAgain; anything else (403 for an App without the
// permission, a throttle, a 5xx, an answer that names another organisation or a word billet does
// not know) is could-not-tell, an error, never a person who is not an admin.
//
// MEASURED 2026-12-11 with a classic token: {"state":"active","role":"admin","organization":
// {"login":...,"id":...}}. The App's user token's answer without the permission is GitHub's
// documented 403, owed a measurement on a deployment (#519).
func (u *UserAuth) OrgMembership(ctx context.Context, t UserToken, org string) (Membership, error) {
	if org == "" || !validName(org+"/x") {
		return Membership{}, fmt.Errorf("%w: %q is not an organisation's name", errNoAnswer, org)
	}

	body, err := u.get(ctx, t, u.api+"/user/memberships/orgs/"+url.PathEscape(org))
	if err != nil {
		if refused, ok := errors.AsType[*APIError](err); ok && refused.Status == http.StatusNotFound {
			return Membership{Role: OrgNotMember}, nil
		}

		return Membership{}, err
	}

	var got struct {
		State        string `json:"state"`
		Role         string `json:"role"`
		Organization *struct {
			Login string `json:"login"`
			ID    int64  `json:"id"`
		} `json:"organization"`
	}
	// THE LOGIN IN ASCII BEFORE IT IS COMPARED WITHOUT CASE: strings.EqualFold folds Unicode, so
	// the Kelvin sign would otherwise answer for a k.
	if err := json.Unmarshal(body, &got); err != nil || !uniqueKeys(body) || got.Organization == nil ||
		got.Organization.ID <= 0 || !validName(got.Organization.Login+"/x") ||
		!strings.EqualFold(got.Organization.Login, org) {
		return Membership{}, fmt.Errorf("%w: GitHub's membership answer names no organisation, or another",
			errNoAnswer)
	}

	switch {
	case got.State == "pending":
		return Membership{Role: OrgNotMember}, nil
	case got.State != "active":
		return Membership{}, fmt.Errorf("%w: GitHub's membership answer has a state billet does not know",
			errNoAnswer)
	case got.Role == "admin":
		return Membership{Role: OrgAdmin, OrgID: got.Organization.ID}, nil
	case got.Role == "member":
		return Membership{Role: OrgMember, OrgID: got.Organization.ID}, nil
	default:
		return Membership{}, fmt.Errorf("%w: GitHub's membership answer has a role billet does not know",
			errNoAnswer)
	}
}
