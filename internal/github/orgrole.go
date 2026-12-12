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

// The roles OrgRoleOf answers. The zero value is none of them, which nothing reads as a role.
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

// OrgRoleOf is the person's role in org, read with their own token: GET
// /user/memberships/orgs/{org}, which needs the sign-in App's organisation permission "Members:
// read" (#519 phase 5d).
//
// THREE ANSWERS, NEVER TWO: a 200 naming the organisation, a state and a role answers active
// admin, active member, or (pending) not a member; a 404 is not a member; a token GitHub refuses
// is ErrSignInAgain; anything else (403 for an App without the permission, a throttle, a 5xx, an
// answer that names another organisation or a word billet does not know) is could-not-tell, an
// error, never a person who is not an admin.
//
// MEASURED 2026-12-11 with a classic token: {"state":"active","role":"admin","organization":
// {"login":...}}. The App's user token's answer without the permission is GitHub's documented
// 403, owed a measurement on a deployment (#519).
func (u *UserAuth) OrgRoleOf(ctx context.Context, t UserToken, org string) (OrgRole, error) {
	if org == "" || !validName(org+"/x") {
		return OrgRoleUnknown, fmt.Errorf("%w: %q is not an organisation's name", errNoAnswer, org)
	}

	body, err := u.get(ctx, t, u.api+"/user/memberships/orgs/"+url.PathEscape(org))
	var refused *APIError
	switch {
	case errors.As(err, &refused) && refused.Status == http.StatusNotFound:
		return OrgNotMember, nil
	case err != nil:
		return OrgRoleUnknown, err
	}

	var got struct {
		State        string `json:"state"`
		Role         string `json:"role"`
		Organization *struct {
			Login string `json:"login"`
		} `json:"organization"`
	}
	if err := json.Unmarshal(body, &got); err != nil || !uniqueKeys(body) || got.Organization == nil ||
		!strings.EqualFold(got.Organization.Login, org) {
		return OrgRoleUnknown, fmt.Errorf("%w: GitHub's membership answer names no organisation, or another",
			errNoAnswer)
	}

	switch {
	case got.State == "pending":
		return OrgNotMember, nil
	case got.State != "active":
		return OrgRoleUnknown, fmt.Errorf("%w: GitHub's membership answer has a state billet does not know",
			errNoAnswer)
	case got.Role == "admin":
		return OrgAdmin, nil
	case got.Role == "member":
		return OrgMember, nil
	default:
		return OrgRoleUnknown, fmt.Errorf("%w: GitHub's membership answer has a role billet does not know",
			errNoAnswer)
	}
}
