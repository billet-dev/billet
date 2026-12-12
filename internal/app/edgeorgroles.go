package app

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
)

// A served organisation's account, proved through the deployment's own installations, is trusted
// for orgAccountKept; a proof that failed is answered as could-not-tell for orgProofBackoff
// before it is tried again; and one proof runs for at most orgProofBudget, whoever waits on it.
const (
	orgAccountKept  = time.Hour
	orgProofBackoff = time.Minute
	orgProofBudget  = 30 * time.Second
)

// orgLogin is the shape of a login compared without case: ASCII alone, since strings.EqualFold
// folds Unicode and the Kelvin sign would otherwise answer for a k.
var orgLogin = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// memberships is what a person's membership of an organisation is read through
// (*github.UserAuth).
type memberships interface {
	OrgMembership(ctx context.Context, t github.UserToken, org string) (github.Membership, error)
}

// edgeOrgRoles answers the edge whether a person owns an organisation the deployment serves whole
// (#519 phase 5d): GitHub's word on their membership, read with their own token, held to the
// account the deployment's own installations of that whole organisation prove is at the login, so
// an organisation that took a served login after it was given up is never the one served, and an
// installation on one repository never proves a whole organisation.
type edgeOrgRoles struct {
	members memberships
	// prove is the account at a served organisation's login, proved through the targets that
	// serve it whole.
	prove func(ctx context.Context, login string) (github.Account, error)
	now   func() time.Time

	mu     sync.Mutex
	proved map[string]orgProof
	flying map[string]*orgProofCall
}

// orgProof is a proof's outcome: an account, or the failure kept until the backoff passes.
type orgProof struct {
	id  int64
	err error
	at  time.Time
}

// orgProofCall is a proof in flight, which every caller for its login waits on.
type orgProofCall struct {
	done  chan struct{}
	proof orgProof
}

func newEdgeOrgRoles(cfg *config.Config, members memberships) *edgeOrgRoles {
	return &edgeOrgRoles{members: members, now: time.Now, proved: map[string]orgProof{},
		flying: map[string]*orgProofCall{},
		prove: func(ctx context.Context, login string) (github.Account, error) {
			return proveWholeOrganisation(ctx, cfg, login, proveAccountAmong)
		}}
}

// accountProver is proveAccountAmong's shape: the account at a login as some targets prove it.
type accountProver func(ctx context.Context, cfg *config.Config, login string, targets []config.GitHubTarget,
) (github.Account, error)

// proveWholeOrganisation is the account at login as among proves it from the targets serving that
// organisation whole, by ResolveServedOwner's rule; a repository target is never asked.
func proveWholeOrganisation(ctx context.Context, cfg *config.Config, login string, among accountProver,
) (github.Account, error) {
	whole := wholeOrganisationTargets(cfg.GitHubTargets(), login)
	if len(whole) == 0 {
		return github.Account{}, fmt.Errorf("no target serves the organisation %s whole", login)
	}

	return among(ctx, cfg, login, whole)
}

// wholeOrganisationTargets is the targets serving the organisation at login whole, never one of
// its repositories.
func wholeOrganisationTargets(targets []config.GitHubTarget, login string) []config.GitHubTarget {
	var whole []config.GitHubTarget
	for _, t := range targets {
		if !t.IsRepository() && orgLogin.MatchString(t.Org) && strings.EqualFold(t.Org, login) {
			whole = append(whole, t)
		}
	}

	return whole
}

// OrgRoleOf is the person's role in org: a member or not as GitHub says, an owner only of the
// organisation proved to be the one served, and could-not-tell (an error) for anything else. A
// token GitHub refuses is github.ErrSignInAgain, as the membership read answers it.
func (o *edgeOrgRoles) OrgRoleOf(ctx context.Context, t github.UserToken, org string) (github.OrgRole, error) {
	if !orgLogin.MatchString(org) {
		return github.OrgRoleUnknown, fmt.Errorf("%q is not an organisation's login", org)
	}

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

// accountOf is GitHub's id for the account served whole at login: kept for orgAccountKept once
// proved, a failure answered again for orgProofBackoff, and one proof at a time a login, made
// under a bound of its own so a caller that gives up fails nobody waiting on it.
func (o *edgeOrgRoles) accountOf(ctx context.Context, login string) (int64, error) {
	key := strings.ToLower(login)

	o.mu.Lock()
	// READ UNDER THE LOCK, so a proof published just now is never older than the moment it is
	// judged at.
	now := o.now()
	if p, ok := o.proved[key]; ok && now.Sub(p.at) >= 0 {
		switch {
		case p.err == nil && now.Sub(p.at) < orgAccountKept:
			o.mu.Unlock()

			return p.id, nil
		case p.err != nil && now.Sub(p.at) < orgProofBackoff:
			o.mu.Unlock()

			return 0, p.err
		}
	}
	c, flying := o.flying[key]
	if !flying {
		c = &orgProofCall{done: make(chan struct{})}
		o.flying[key] = c
		go o.run(context.WithoutCancel(ctx), key, login, c)
	}
	o.mu.Unlock()

	select {
	case <-c.done:
		return c.proof.id, c.proof.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// run makes one proof for c, keeps its outcome, and then tells every caller waiting on it.
//
// ENDED AT ITS BOUND whether or not the proof returns: a part of it that does not heed its context
// (a key file read) must not hold its login's proofs for good. What it answers late is dropped.
// A proof is dated when it ends, so a slow failure is answered again for its whole backoff.
func (o *edgeOrgRoles) run(ctx context.Context, key, login string, c *orgProofCall) {
	ctx, cancel := context.WithTimeout(ctx, orgProofBudget)
	defer cancel()

	answered := make(chan orgProof, 1)
	go func() {
		var proof orgProof
		defer func() {
			if p := recover(); p != nil {
				proof = orgProof{err: fmt.Errorf("proving %s panicked: %v", login, p)}
			}
			answered <- proof
		}()
		account, err := o.prove(ctx, login)
		switch {
		case err != nil:
			proof.err = err
		case account.ID <= 0:
			proof.err = errors.New("no account was proved at " + login)
		default:
			proof.id = account.ID
		}
	}()

	var proof orgProof
	select {
	case proof = <-answered:
	case <-ctx.Done():
	}
	// AN ANSWER AT OR PAST THE BOUND IS NOT KEPT, whichever the select took when both were ready.
	if ctx.Err() != nil {
		proof = orgProof{err: fmt.Errorf("proving %s: %w", login, ctx.Err())}
	}

	o.mu.Lock()
	proof.at = o.now()
	o.proved[key] = proof
	delete(o.flying, key)
	o.mu.Unlock()

	c.proof = proof
	close(c.done)
}
