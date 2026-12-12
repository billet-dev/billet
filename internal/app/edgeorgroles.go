package app

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
)

// orgAccountKept is how long a served organisation's account, proved through the deployment's
// own installations, is trusted before it is proved again.
const orgAccountKept = time.Hour

// memberships is what a person's membership of an organisation is read through
// (*github.UserAuth).
type memberships interface {
	OrgMembership(ctx context.Context, t github.UserToken, org string) (github.Membership, error)
}

// edgeOrgRoles answers the edge whether a person owns an organisation the deployment serves
// (#519 phase 5d): GitHub's word on their membership, read with their own token, held to the
// account the deployment's own installations prove is at that login, so an organisation that
// took a served login after it was given up is never the one served.
type edgeOrgRoles struct {
	members memberships
	// prove is the account at a served login, proved through the targets that serve it
	// (ResolveServedOwner).
	prove func(ctx context.Context, login string) (github.Account, error)
	now   func() time.Time

	mu     sync.Mutex
	proved map[string]provedAccount
}

type provedAccount struct {
	id int64
	at time.Time
}

func newEdgeOrgRoles(cfg *config.Config, members memberships) *edgeOrgRoles {
	return &edgeOrgRoles{members: members, now: time.Now, proved: map[string]provedAccount{},
		prove: func(ctx context.Context, login string) (github.Account, error) {
			return ResolveServedOwner(ctx, cfg, login)
		}}
}

// OrgRoleOf is the person's role in org: a member or not as GitHub says, an owner only of the
// organisation proved to be the one served, and could-not-tell (an error) for anything else.
func (o *edgeOrgRoles) OrgRoleOf(ctx context.Context, t github.UserToken, org string) (github.OrgRole, error) {
	m, err := o.members.OrgMembership(ctx, t, org)
	switch {
	case err != nil:
		return github.OrgRoleUnknown, err
	case m.Role != github.OrgAdmin:
		return m.Role, nil
	}

	id, err := o.accountOf(ctx, org)
	switch {
	case err != nil:
		return github.OrgRoleUnknown, fmt.Errorf("the organisation served at %s could not be proved: %w", org, err)
	case id != m.OrgID:
		return github.OrgRoleUnknown, fmt.Errorf("GitHub answered for organisation %d at %s, and the deployment "+
			"serves organisation %d there; the login may have been renamed and taken", m.OrgID, org, id)
	}

	return github.OrgAdmin, nil
}

// accountOf is GitHub's id for the account served at login, kept for orgAccountKept once proved.
// A proof that failed is kept for nothing.
func (o *edgeOrgRoles) accountOf(ctx context.Context, login string) (int64, error) {
	key := strings.ToLower(login)
	now := o.now()

	o.mu.Lock()
	p, ok := o.proved[key]
	o.mu.Unlock()
	if ok && now.Sub(p.at) >= 0 && now.Sub(p.at) < orgAccountKept {
		return p.id, nil
	}

	account, err := o.prove(ctx, login)
	if err != nil {
		return 0, err
	}
	if account.ID <= 0 {
		return 0, fmt.Errorf("no account was proved at %s", login)
	}

	o.mu.Lock()
	o.proved[key] = provedAccount{id: account.ID, at: now}
	o.mu.Unlock()

	return account.ID, nil
}
