package webauth

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Kind is how a request's person or program was authenticated.
type Kind string

// The ways a request is authenticated (ADR-036).
const (
	// KindGitHub is a person signed in with the deployment's sign-in App.
	KindGitHub Kind = "github"
	// KindOIDC is a person or program a configured issuer vouched for.
	KindOIDC Kind = "oidc"
	// KindApplication is a program an operator registered, by one of its keys
	// (#1025): no person, and never counted as one.
	KindApplication Kind = "application"
)

// IssuerApplication is the Issuer of an application's principal.
const IssuerApplication = "application"

// Principal is who a request is for. The zero value is nobody.
type Principal struct {
	Kind Kind
	// Issuer is "github" for a GitHub person, else the issuer's identifier.
	Issuer string
	// Subject is the GitHub login or the issuer's sub claim; SubjectID GitHub's
	// numeric user id, empty for an issuer's subject.
	Subject     string
	SubjectID   string
	DisplayName string
	// SessionID is the session the request presented, empty for a bearer token.
	SessionID string
	// LinkedID and LinkedLogin are the GitHub account an issuer's subject linked
	// (ADR-036), GitHub's decimal id and login, empty for none and for a GitHub
	// person, who is themselves.
	LinkedID    string
	LinkedLogin string
	// TokenID is the grant a billet-minted token names, empty for anything else.
	// A token acts for the GitHub person who approved it, so Kind is KindGitHub.
	TokenID string
	// TokenClient is the client a billet-minted token was approved for, as its
	// record names it (CLIClientID for billet's own command line), empty for
	// anything else.
	TokenClient string
	// ApplicationID and KeyID are the application and the key of a request an
	// application's key authenticated (KindApplication), empty for anything else.
	// Its Subject is the application's name and its Issuer IssuerApplication. What
	// it acts on is scoped by ApplicationID alone, never by anything the request
	// says.
	ApplicationID string
	KeyID         string
}

// GitHubID is GitHub's numeric id for the GitHub person a request counts as: a
// GitHub person's own, or the account an issuer's subject linked. False for
// anybody else, an unlinked issuer's subject and a session from before ids were
// kept included; never a guess at one.
func (p Principal) GitHubID() (int64, bool) {
	switch p.Kind {
	case KindGitHub:
		return githubID(p.SubjectID)
	case KindOIDC:
		return githubID(p.LinkedID)
	}

	return 0, false
}

// GitHubLogin is the GitHub login of the person GitHubID names, false whenever
// GitHubID is: a GitHub sign-in's subject, or the login an issuer's subject
// linked. Read it rather than Subject, which is an issuer's own name for anyone
// else.
func (p Principal) GitHubLogin() (string, bool) {
	if _, ok := p.GitHubID(); !ok {
		return "", false
	}

	login := p.Subject
	if p.Kind == KindOIDC {
		login = p.LinkedLogin
	}

	return login, login != ""
}

// githubID is a GitHub id as a session keeps it: a positive decimal written
// plainly, and nothing else.
func githubID(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}

	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != s {
		return 0, false
	}

	return n, true
}

// Scope is what a principal may see: whole organisations and single
// repositories, each lower-cased as GitHub compares names, and, where GitHub
// named them, each by its id. The zero value sees nothing, which is what every
// unknown answer becomes.
//
// A NAME IS GIVEN TO ANOTHER REPOSITORY ONCE ITS HOLDER IS RENAMED OR DELETED
// (#519), so what a job's history shows is admitted by GitHub's ids alone
// (SeesIDs); the names decide only what the deployment serves and what a route
// whose subject is a name, such as a workspace's repository, reads.
type Scope struct {
	owners       map[string]bool
	repositories map[string]bool
	// ownerIDs and repositoryIDs are GitHub's ids for owners seen whole and single
	// repositories, keyed by id with the name each was read for, a repository's
	// with its owner's id too.
	ownerIDs      map[int64]string
	repositoryIDs map[int64]Repository
}

// Owner is an owner seen whole, by name and GitHub's id for it, zero where none
// was read.
type Owner struct {
	Name string
	ID   int64
}

// Repository is a repository seen, owner/name, by GitHub's id for it and its
// owner, zero where none was read.
type Repository struct {
	Name        string
	ID, OwnerID int64
}

// NewScope is a scope of owners seen whole and single repositories, by name
// alone: it admits no job's history, which is admitted by id.
func NewScope(owners, repositories []string) Scope {
	os := make([]Owner, 0, len(owners))
	for _, o := range owners {
		os = append(os, Owner{Name: o})
	}
	rs := make([]Repository, 0, len(repositories))
	for _, r := range repositories {
		rs = append(rs, Repository{Name: r})
	}

	return NewScopeOf(os, rs)
}

// NewScopeOf is a scope of owners seen whole and single repositories, each by its
// name and, where it is positive, GitHub's id.
func NewScopeOf(owners []Owner, repositories []Repository) Scope {
	s := Scope{owners: map[string]bool{}, repositories: map[string]bool{}, ownerIDs: map[int64]string{},
		repositoryIDs: map[int64]Repository{}}
	for _, o := range owners {
		name := strings.ToLower(strings.TrimSpace(o.Name))
		if name == "" || strings.Contains(name, "/") {
			continue
		}
		s.owners[name] = true
		if o.ID > 0 {
			s.ownerIDs[o.ID] = name
		}
	}
	for _, r := range repositories {
		owner, name, ok := strings.Cut(strings.ToLower(strings.TrimSpace(r.Name)), "/")
		if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
			continue
		}
		s.repositories[owner+"/"+name] = true
		if r.ID > 0 && r.OwnerID > 0 {
			s.repositoryIDs[r.ID] = Repository{Name: owner + "/" + name, ID: r.ID, OwnerID: r.OwnerID}
		}
	}

	return s
}

// SeesIDs says the scope covers the repository GitHub knows by repositoryID,
// owned by ownerID: an owner it sees whole by that id, or that repository by its
// id. Zero or a negative id is seen by nobody: a job whose repository's ids were
// never proved is no reader's to see (#519).
func (s Scope) SeesIDs(repositoryID, ownerID int64) bool {
	if repositoryID <= 0 || ownerID <= 0 {
		return false
	}
	_, owner := s.ownerIDs[ownerID]
	_, repository := s.repositoryIDs[repositoryID]

	return owner || repository
}

// Sees says the scope covers repo, owner/name. An empty or malformed name is
// seen by nobody: a job whose repository was never recorded is no one's to see.
func (s Scope) Sees(repo string) bool {
	owner, name, ok := strings.Cut(strings.ToLower(repo), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return false
	}

	return s.owners[owner] || s.repositories[owner+"/"+name]
}

// Unresolved says the scope sees repo by name, owner/name, with no id of GitHub's bound for the
// repository or its owner: whether it sees the repository GitHub's ids name is could-not-tell (#519).
func (s Scope) Unresolved(repo string) bool {
	if !s.Sees(repo) {
		return false
	}
	owner, _, _ := strings.Cut(strings.ToLower(repo), "/")
	ownerBound, repoBound := false, false
	for _, name := range s.ownerIDs {
		ownerBound = ownerBound || name == owner
	}
	for _, r := range s.repositoryIDs {
		repoBound = repoBound || strings.EqualFold(r.Name, repo)
	}

	// EACH BINDING THAT COULD ADMIT IT ON ITS OWN: the owner whole, or the repository by itself.
	return (s.owners[owner] && !ownerBound) || (s.repositories[strings.ToLower(repo)] && !repoBound)
}

<<<<<<< HEAD
// UnresolvedNames is every owner the scope sees whole and every single repository it sees by name alone,
// GitHub having given no id for it, sorted (#1996): whose jobs the scope can neither admit nor refuse, so
// lists and figures leave them out until GitHub answers.
func (s Scope) UnresolvedNames() []string {
	bound := map[string]bool{}
	for _, name := range s.ownerIDs {
		bound[name] = true
	}
	for _, r := range s.repositoryIDs {
		bound[strings.ToLower(r.Name)] = true
	}
	out := []string{}
	for _, o := range sortedKeys(s.owners) {
		if !bound[o] {
			out = append(out, o)
		}
	}
	for _, r := range sortedKeys(s.repositories) {
		if !bound[r] {
			out = append(out, r)
		}
	}
	slices.Sort(out)

	return out
}

=======
>>>>>>> origin/main
// Empty says the scope sees nothing.
func (s Scope) Empty() bool { return len(s.owners) == 0 && len(s.repositories) == 0 }

// Owners is the owners seen whole, sorted.
func (s Scope) Owners() []string { return sortedKeys(s.owners) }

// Repositories is the single repositories seen, sorted.
func (s Scope) Repositories() []string { return sortedKeys(s.repositories) }

// RepositoryIDFor is GitHub's id for the single repository the scope sees by the name
// repo, without case, and false where it holds none.
func (s Scope) RepositoryIDFor(repo string) (int64, bool) {
	for id, r := range s.repositoryIDs {
		if strings.EqualFold(r.Name, repo) {
			return id, true
		}
	}

	return 0, false
}

// OwnerBindings is each owner seen whole by GitHub's id, with the name it was read for.
func (s Scope) OwnerBindings() map[int64]string { return maps.Clone(s.ownerIDs) }

// RepositoryBindings is each repository seen by GitHub's id, with the name it was read for.
func (s Scope) RepositoryBindings() map[int64]string {
	out := make(map[int64]string, len(s.repositoryIDs))
	for id, r := range s.repositoryIDs {
		out[id] = r.Name
	}

	return out
}

// OwnerIDs is GitHub's ids for the owners seen whole, sorted.
func (s Scope) OwnerIDs() []int64 {
	out := make([]int64, 0, len(s.ownerIDs))
	for id := range s.ownerIDs {
		out = append(out, id)
	}
	slices.Sort(out)

	return out
}

// RepositoryIDs is GitHub's ids for the single repositories seen, sorted.
func (s Scope) RepositoryIDs() []int64 {
	out := make([]int64, 0, len(s.repositoryIDs))
	for id := range s.repositoryIDs {
		out = append(out, id)
	}
	slices.Sort(out)

	return out
}

// Within is the part of s the served scope covers: an owner only if it is served
// whole, a repository only if its owner is served whole or it is served itself,
// each with s's id for it. A grant can therefore never reach past what the
// deployment serves.
func (s Scope) Within(served Scope) Scope {
	out := Scope{owners: map[string]bool{}, repositories: map[string]bool{}, ownerIDs: map[int64]string{},
		repositoryIDs: map[int64]Repository{}}
	for o := range s.owners {
		if served.owners[o] {
			out.owners[o] = true
		}
	}
	for r := range s.repositories {
		if served.Sees(r) {
			out.repositories[r] = true
		}
	}
	for id, o := range s.ownerIDs {
		if out.owners[o] {
			out.ownerIDs[id] = o
		}
	}
	for id, r := range s.repositoryIDs {
		if out.repositories[r.Name] {
			out.repositoryIDs[id] = r
		}
	}

	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)

	return out
}

// Grant is what one authenticated request may do: who it is for, what they may
// see, until when, and a context that ends when the grant stops holding.
//
// AUTHORISATION LASTS AS LONG AS IT HOLDS, NOT AS LONG AS A CONNECTION DOES
// (ADR-017): a request's context derives from its grant's, so a revocation, an
// expiry or a changed scope ends every request and stream it authorised.
type Grant struct {
	Principal Principal
	ExpiresAt time.Time
	// Resource is the one resource a billet-minted token was approved for (an
	// origin's /mcp or /api/v1), and Scopes what it was approved to do there, or
	// what an application's key carries; both empty for a session or an issuer's
	// token, which is the person themselves.
	Resource string
	Scopes   []string

	mu     sync.Mutex
	scope  Scope
	admin  OrgAdmin
	done   context.Context //nolint:containedctx // the authorisation's life, which every request it allows derives from (ADR-017)
	cancel context.CancelFunc
}

// NewGrant is a grant that holds until End, ExpiresAt or the end of ctx, which is
// the edge's own life, whichever is first.
func NewGrant(ctx context.Context, p Principal, scope Scope, expiresAt time.Time) *Grant {
	done, cancel := context.WithDeadline(ctx, expiresAt)

	return &Grant{Principal: p, ExpiresAt: expiresAt, scope: scope, done: done, cancel: cancel}
}

// NewApplicationGrant is a grant for an application's key: it permits the key's
// scopes and nothing else. A zero expiresAt is a key made with no expiry, whose
// grant holds until it is ended (a revocation, the edge stopping).
func NewApplicationGrant(ctx context.Context, p Principal, scopes []string, expiresAt time.Time) *Grant {
	var (
		done   context.Context
		cancel context.CancelFunc
	)
	if expiresAt.IsZero() {
		done, cancel = context.WithCancel(ctx)
	} else {
		done, cancel = context.WithDeadline(ctx, expiresAt)
	}

	return &Grant{Principal: p, ExpiresAt: expiresAt, Scopes: slices.Clone(scopes), done: done, cancel: cancel}
}

// NewTokenGrant is a grant for a billet-minted token: NewGrant, bound to the
// resource and scopes the person approved.
func NewTokenGrant(ctx context.Context, p Principal, resource string, scopes []string, expiresAt time.Time,
) *Grant {
	g := NewGrant(ctx, p, Scope{}, expiresAt)
	g.Resource, g.Scopes = resource, slices.Clone(scopes)

	return g
}

// IsToken says the grant is a billet-minted token's.
func (g *Grant) IsToken() bool { return g.Principal.TokenID != "" }

// CLIClientID is billet's own command line, the one client the edge's device grant serves.
const CLIClientID = "billet-cli"

// OwnHand says the grant is its person's own hand (#1623, #1321): a browser session, or a token
// minted to billet's own command line. Anything else (a token minted to another client, which may
// be a connector acting for a chat whose words someone else wrote, an issuer's bearer token, an
// application's key) is not, and never starts work on its own: a task it asks waits for its
// owner, and a schedule it asks runs nothing its owner did not confirm.
func (g *Grant) OwnHand() bool {
	p := g.Principal
	if p.Kind == KindApplication {
		return false
	}

	if p.TokenID != "" {
		return p.TokenClient == CLIClientID
	}

	return p.SessionID != ""
}

// The clients a grant acts through, as billet records who made or changed what (#1656), beside a
// billet-minted token's own client id.
const (
	// ClientSession is a browser session's.
	ClientSession = "session"
	// ClientIssuer is an issuer's bearer token's, presented on each request.
	ClientIssuer = "issuer"
	// ClientApplication is an application's key's.
	ClientApplication = "application"
	// ClientToken is a billet-minted token whose record named no client, which none does.
	ClientToken = "token"
)

// Client names what the grant acts through: a billet-minted token's client id (CLIClientID for
// billet's own command line), ClientSession, ClientIssuer or ClientApplication. Never empty: a
// record of it is a record of a grant.
func (g *Grant) Client() string {
	p := g.Principal

	switch {
	case p.Kind == KindApplication:
		return ClientApplication
	case p.TokenID != "" && p.TokenClient != "":
		return p.TokenClient
	case p.TokenID != "":
		return ClientToken
	case p.SessionID != "":
		return ClientSession
	}

	return ClientIssuer
}

// IsApplication says the grant is an application's key's.
func (g *Grant) IsApplication() bool { return g.Principal.Kind == KindApplication }

// Permits says the grant may do what scope names: a session or an issuer's
// token is its person, and may do whatever the route allows that person; a
// billet-minted token only what it was approved for, and an application's key
// only the scopes it carries.
func (g *Grant) Permits(scope string) bool {
	if !g.IsToken() && !g.IsApplication() {
		return true
	}

	return slices.Contains(g.Scopes, scope)
}

// Scope is what the grant sees now.
func (g *Grant) Scope() Scope {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.scope
}

// Rescope replaces what the grant sees and ends the grant if the new scope sees
// less: a request authorised for a repository the person can no longer see must
// not keep running. It answers whether the grant still holds.
func (g *Grant) Rescope(next Scope) bool {
	// AN ENDED GRANT IS NOT WIDENED BACK INTO HOLDING: what ended it (a
	// revocation, an expiry) decided, and a later scope does not undo that.
	if !g.Holds() {
		return false
	}

	g.mu.Lock()
	narrowed := !covers(next, g.scope)
	g.scope = next
	g.mu.Unlock()

	if narrowed {
		g.End()
	}

	return !narrowed
}

// covers says wide sees all narrow does, by name and by id: a name now held by
// another repository is a repository narrow saw that wide does not.
func covers(wide, narrow Scope) bool {
	for o := range narrow.owners {
		if !wide.owners[o] {
			return false
		}
	}
	for r := range narrow.repositories {
		if !wide.Sees(r) {
			return false
		}
	}
	for id := range narrow.ownerIDs {
		if _, ok := wide.ownerIDs[id]; !ok {
			return false
		}
	}
	// A REPOSITORY BY ITS OWN ID: its owner held whole sees only the jobs recorded under that owner,
	// never those from before a transfer.
	for id := range narrow.repositoryIDs {
		if _, ok := wide.repositoryIDs[id]; !ok {
			return false
		}
	}

	return true
}

// OrgAdmin is what GitHub said of whether the person owns an organisation the deployment serves
// whole (#519 phase 5d), as the edge last asked it: Of the organisations they own, Asked whether
// it asked at all (it asks only a GitHub sign-in, with the person's own token, where the
// deployment opts in), and Known whether every answer came. Asked and not Known is could-not-tell,
// never not an owner. The zero value was never asked.
type OrgAdmin struct {
	Of    []string
	Asked bool
	Known bool
	// Unknown is the organisations GitHub did not answer for, by name: Known is false where any is.
	Unknown []string
}

// SetOrgAdmin records what GitHub said of the person's ownership, as a sign-in or a recheck read
// it, and ends the grant if it no longer owns an organisation it did, as Rescope ends one that
// sees less: a request the old ownership authorised (the fleet) must not keep running. It answers
// whether the grant still holds.
func (g *Grant) SetOrgAdmin(a OrgAdmin) bool {
	if !g.Holds() {
		return false
	}

	g.mu.Lock()
	lost := false
	for _, org := range g.admin.Of {
		if !slices.Contains(a.Of, org) {
			lost = true
		}
	}
	a.Of, a.Unknown = slices.Clone(a.Of), slices.Clone(a.Unknown)
	g.admin = a
	g.mu.Unlock()

	if lost {
		g.End()
	}

	return !lost
}

// OrgAdmin is what GitHub last said of the person's ownership.
func (g *Grant) OrgAdmin() OrgAdmin {
	g.mu.Lock()
	defer g.mu.Unlock()

	a := g.admin
	a.Of, a.Unknown = slices.Clone(a.Of), slices.Clone(a.Unknown)

	return a
}

// Done is closed when the grant stops holding.
func (g *Grant) Done() <-chan struct{} { return g.done.Done() }

// Holds says the grant has not ended or expired.
func (g *Grant) Holds() bool { return g.done.Err() == nil }

// HoldsAt says the grant holds and its deadline (its own expiry, or the earlier end of what
// it was made under) has not passed by now: the clock decides a deadline before the timer
// that ends the grant has run.
func (g *Grant) HoldsAt(now time.Time) bool {
	if d, ok := g.done.Deadline(); ok && !now.Before(d) {
		return false
	}

	return g.Holds()
}

// End ends the grant and every request that derives from it.
func (g *Grant) End() { g.cancel() }

// Bind is ctx ending when either it or the grant does.
func (g *Grant) Bind(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(g.done, cancel)

	return ctx, func() {
		stop()
		cancel()
	}
}

type grantKey struct{}

// WithGrant is ctx carrying the request's grant.
func WithGrant(ctx context.Context, g *Grant) context.Context {
	return context.WithValue(ctx, grantKey{}, g)
}

// GrantFrom is the grant a request carries. False is a request the edge did not
// authenticate, which every handler refuses.
func GrantFrom(ctx context.Context) (*Grant, bool) {
	g, ok := ctx.Value(grantKey{}).(*Grant)

	return g, ok && g != nil
}
