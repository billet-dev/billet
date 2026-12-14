package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// NameIdentities reads GitHub's ids for the repository or account a name names
// now, through a target's installation (#519).
type NameIdentities interface {
	RepositoryIdentity(ctx context.Context, owner, repository string) (VisibleRepository, error)
	OwnerIdentity(ctx context.Context, login string) (int64, error)
}

var _ NameIdentities = (*runnerGroupPolicyClient)(nil)

// RepositoryIdentity is GitHub's ids for the repository its owner/name names now
// and for its owner (#519), read through the target's installation, following no
// redirect: GitHub answers a renamed repository's old name with a redirect to its
// new one, which names another repository than one a later holder of the old
// name would be, so a redirect is no answer. A name whose answer names another,
// or omits either id, is could-not-tell.
func (c *runnerGroupPolicyClient) RepositoryIdentity(ctx context.Context, owner, repository string,
) (VisibleRepository, error) {
	if !c.configured() {
		return VisibleRepository{}, ErrRunEvidenceUnavailable
	}
	endpoint, err := repositoryEndpoint(c.base, owner, repository)
	if err != nil {
		return VisibleRepository{}, err
	}
	token, err := c.installationToken(ctx)
	if err != nil {
		return VisibleRepository{}, err
	}
	raw, err := c.get(withoutRedirects(ctx), token, endpoint, "read repository identity")
	if err != nil {
		return VisibleRepository{}, err
	}

	var body struct {
		FullName *string `json:"full_name"`
		ID       *int64  `json:"id"`
		Owner    *struct {
			ID *int64 `json:"id"`
		} `json:"owner"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return VisibleRepository{}, fmt.Errorf("github: decode read repository identity: %w", err)
	}
	if body.FullName == nil || body.ID == nil || *body.ID <= 0 || body.Owner == nil || body.Owner.ID == nil ||
		*body.Owner.ID <= 0 {
		return VisibleRepository{}, errors.New("github: the repository's identity was incomplete")
	}
	if !strings.EqualFold(*body.FullName, owner+"/"+repository) {
		return VisibleRepository{}, fmt.Errorf("github: asked for %s/%s and was answered with another repository",
			owner, repository)
	}

	return VisibleRepository{FullName: *body.FullName, ID: *body.ID, OwnerID: *body.Owner.ID}, nil
}

// OwnerIdentity is GitHub's id for the account login names now, an organisation
// or a user (#519), read through the target's installation, following no
// redirect. An answer naming another login, or no positive id, is could-not-tell.
func (c *runnerGroupPolicyClient) OwnerIdentity(ctx context.Context, login string) (int64, error) {
	if !c.configured() {
		return 0, ErrRunEvidenceUnavailable
	}
	if login == "" || login == "." || login == ".." || strings.ContainsAny(login, "/\\?#%\x00\r\n") {
		return 0, fmt.Errorf("github: %q is not an account's login", login)
	}
	token, err := c.installationToken(ctx)
	if err != nil {
		return 0, err
	}
	raw, err := c.get(withoutRedirects(ctx), token, c.base+"/users/"+url.PathEscape(login), "read account identity")
	if err != nil {
		return 0, err
	}

	var body struct {
		Login *string `json:"login"`
		ID    *int64  `json:"id"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return 0, fmt.Errorf("github: decode read account identity: %w", err)
	}
	if body.Login == nil || body.ID == nil || *body.ID <= 0 {
		return 0, errors.New("github: the account's identity was incomplete")
	}
	if !strings.EqualFold(*body.Login, login) {
		return 0, fmt.Errorf("github: asked for %s and was answered with another account", login)
	}

	return *body.ID, nil
}
