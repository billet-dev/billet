// Package edge is the control plane's one listener for browsers and programs
// (ADR-035): sign-in through the deployment's sign-in GitHub App or a configured
// OpenID Connect issuer (ADR-036), sessions and their revocation, and the API it
// mounts behind them.
//
// EVERY REQUEST BUT THE START OF SIGN-IN CARRIES ITS AUTHENTICATION, and every
// authenticated request is authorised for what it names by the API, from the
// grant this package puts in its context. Missing, unknown or unreadable
// authentication refuses; could-not-tell is reported as such (503) and is never
// yes.
//
// It reaches the ledger only through the SessionStore it is handed, GitHub only
// through the GitHub client it is handed, and an issuer only through the
// Issuers it is handed, so a test drives every refusal with a stand-in for each.
package edge

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/oidc"
	"github.com/billet-dev/billet/internal/webauth"
)

// ErrNoSession is a token no standing row names: never handed out, or forgotten
// past retention.
var ErrNoSession = errors.New("edge: no such session")

// Session is one session as the store holds it. EndedAt is zero while it stands.
type Session struct {
	ID          string
	CSRFHash    string
	Kind        webauth.Kind
	Issuer      string
	Subject     string
	SubjectID   string
	DisplayName string
	CreatedAt   time.Time
	ExpiresAt   time.Time
	EndedAt     time.Time
	// Linked is the GitHub account an issuer's subject linked, which the session
	// carries; zero for none.
	Linked GitHubLink
	// ByAssertion says an identity-aware proxy's token made the session, which
	// is then held to one on every request.
	ByAssertion bool
	// LinkVersion counts the changes to the session's link, so of two reads of one
	// session the newer can be told.
	LinkVersion int64
}

// GitHubLink is a GitHub account by GitHub's id and login; the zero value is
// none.
type GitHubLink struct {
	ID    int64
	Login string
}

// NewLink is a link to write: the subject of an issuer, the GitHub account
// GitHub just proved is theirs, and the standing session the proof began from.
type NewLink struct {
	Issuer    string
	Subject   string
	GitHub    GitHubLink
	SessionID string
	// NotAfter, when set, is when the request asking for the link stops being
	// vouched for: the store refuses, ErrLinkTooLate, a write it would make then or
	// later.
	NotAfter time.Time
}

// ErrLinkChanged is an unlink of an account no longer the one linked.
var ErrLinkChanged = errors.New("edge: the linked GitHub account is not the one the request names")

// ErrLinkTooLate is a link the store would have written after its request
// stopped being vouched for.
var ErrLinkTooLate = errors.New("edge: the request asking for this link is no longer vouched for")

// ErrSessionExpired is a session whose own expiry passed before the store
// reached it to write it: nothing was written, and the person signs in again.
var ErrSessionExpired = errors.New("edge: the session would have expired before it was written")

// ErrTooManySessions is a person already holding as many sessions from a proxy's
// assertion as one may.
var ErrTooManySessions = errors.New("edge: this person holds as many sessions as one may")

// ErrLinkedElsewhere is a GitHub account another subject of the issuer linked.
var ErrLinkedElsewhere = errors.New("edge: that GitHub account is linked to another identity at this issuer")

// standsAt says the session authorises requests at now.
func (s *Session) standsAt(now time.Time) bool {
	return s.EndedAt.IsZero() && !s.ExpiresAt.IsZero() && now.Before(s.ExpiresAt)
}

// NewSession is a session to write: its id, the hashes of its tokens, who it is
// for and until when.
type NewSession struct {
	ID          string
	TokenHash   string
	CSRFHash    string
	Kind        webauth.Kind
	Issuer      string
	Subject     string
	SubjectID   string
	DisplayName string
	CreatedAt   time.Time
	ExpiresAt   time.Time
	ByAssertion bool
}

// EndedSession is a session that ended, and when.
type EndedSession struct {
	ID      string
	EndedAt time.Time
}

// Why a session ended early, as the store records it.
const (
	EndSignedOut = "signed_out"
	EndRevoked   = "revoked"
	// EndAccessLost is a session the edge ended itself, GitHub no longer vouching for its person
	// or the person seeing nothing billet serves: an ordinary end, unlike a revocation (#1421).
	EndAccessLost = "access_lost"
	// EndLinkUnconfirmed is a session whose link write may or may not have
	// committed: it is ended, and the person signs in again to a session whose row
	// says which.
	EndLinkUnconfirmed = "link_unconfirmed"
)

// SessionStore is where sessions are kept: the ledger, in a deployment.
type SessionStore interface {
	// Create writes a session.
	Create(ctx context.Context, s NewSession) error
	// Read is the session a token's hash names: ErrNoSession for none, and any
	// other error could-not-tell.
	Read(ctx context.Context, tokenHash string) (Session, error)
	// End ends a standing session once, answering whether this call ended it.
	End(ctx context.Context, id, why, by string) (bool, error)
	// EndedSince is the sessions ended after the cursor (since, afterID), oldest
	// first by time and then id, at most limit; an empty afterID takes every
	// session ended at since.
	EndedSince(ctx context.Context, since time.Time, afterID string, limit int) ([]EndedSession, error)
	// Standing is the ids of the sessions standing at now after afterID, in id
	// order, at most limit.
	Standing(ctx context.Context, now time.Time, afterID string, limit int) ([]string, error)

	// CreateLinked writes a session an issuer signed in, carrying the GitHub
	// account its subject linked, read in the same transaction, which it answers
	// (the zero GitHubLink for none).
	CreateLinked(ctx context.Context, s NewSession) (GitHubLink, error)
	// Link links a subject to a GitHub account from the standing session that
	// proved it, ending the subject's other sessions not carrying it, and
	// answers how many. ErrLinkedElsewhere for an account another subject holds,
	// ErrNoSession for a session that no longer stands; nothing is written for
	// either.
	Link(ctx context.Context, l NewLink) (int64, error)
	// Unlink removes a subject's link from their own session and ends every
	// session of theirs, answering whether there was one and how many sessions
	// ended; ErrNoSession, with nothing removed, for a session that no longer
	// stands when the store runs it.
	Unlink(ctx context.Context, issuer, subject, sessionID string, notAfter time.Time, expect int64,
	) (bool, int64, error)
}

// GitHub is the sign-in App's user authorisation (*github.UserAuth).
type GitHub interface {
	AuthorizeURL(redirect, state, challenge string) string
	Exchange(ctx context.Context, code, redirect, verifier string, now time.Time) (github.UserToken, error)
	Refresh(ctx context.Context, t github.UserToken, now time.Time) (github.UserToken, error)
	User(ctx context.Context, t github.UserToken) (github.SignInUser, error)
	VisibleRepositories(ctx context.Context, t github.UserToken) ([]github.VisibleRepository, error)
}

// OrgRoles is what a GitHub person's role in an organisation is read through: OrgMember and
// OrgNotMember are answers, OrgAdmin one for an organisation proved to be the one served, and
// anything else could-not-tell.
type OrgRoles interface {
	OrgRoleOf(ctx context.Context, t github.UserToken, org string) (github.OrgRole, error)
}

// Verifier is one OpenID Connect issuer (*oidc.Issuer).
type Verifier interface {
	Name() string
	CanSignIn() bool
	// Audience is the audience a bearer or an assertion must hold for the edge to
	// take it.
	Audience() string
	Verify(ctx context.Context, raw string, now time.Time) (oidc.Claims, error)
	AuthorizeURL(ctx context.Context, redirect, state, nonce, challenge string, now time.Time) (string, error)
	Exchange(ctx context.Context, code, redirect, verifier, nonce string, now time.Time) (oidc.Claims, error)
}

// Issuer is one configured issuer: the name its routes go by, the issuer, and
// what every subject it vouches for may see.
type Issuer struct {
	Route    string
	Verifier Verifier
	Grant    webauth.Scope
	// Assertion, when set, is where an identity-aware proxy in front of the edge
	// puts this issuer's token: the issuer signs people in from it, and holds
	// each session it made to it on every request (ADR-036).
	Assertion *AssertionSource
	// LinkGitHub lets a person this issuer signed in link their GitHub account.
	LinkGitHub bool
}

// AssertionSource is the request header a proxy puts its token in, and the
// cookie read when the header is absent, empty for none.
type AssertionSource struct {
	Header string
	Cookie string
}

// Options is what the edge is built from.
type Options struct {
	// Origin is the public origin, as a browser writes it in an Origin header;
	// Secure says it is https.
	Origin string
	Secure bool
	// Lifetime is a session's longest life, and Recheck how long what a GitHub
	// person may see is trusted before it is read again.
	Lifetime time.Duration
	Recheck  time.Duration
	// Served is what the deployment serves; no grant reaches past it.
	Served webauth.Scope
	// IssuerGrant, when set, is an issuer's grant as last resolved to GitHub's ids
	// (#519), read without waiting on anything, and that resolution's generation,
	// which changes whenever what it resolved to does; unset, the grant is its names
	// alone, which admit no job's history.
	IssuerGrant func(route string, grant webauth.Scope) (webauth.Scope, uint64)
	Store       SessionStore
	// GitHub is nil when GitHub sign-in is not configured.
	GitHub GitHub
	// OrgRoles, when set, asks GitHub with a GitHub sign-in's own token whether the person owns
	// each organisation Served holds whole, at the sign-in and at every recheck, and records the
	// answer on the session's grant (#519 phase 5d); nil asks nothing. FleetViewer says a person,
	// by GitHub's id, sees the fleet anyway, and is asked nothing.
	OrgRoles    OrgRoles
	FleetViewer func(githubID int64) bool
	Issuers     []Issuer
	// API is mounted at /api/v1/ behind authentication, and Schema served at
	// /api/v1/openapi.json without it.
	API    http.Handler
	Schema []byte
	// Previews serves workspaces' previews on a domain of their own (ADR-040); nil
	// serves none.
	Previews *PreviewOptions
	// Attach opens a terminal in a person's own running workspace over the edge
	// (ADR-040); nil serves no attach, which the API answers as a route it has not.
	Attach AttachSource
	// PeopleSignedOut, when set, is told the GitHub ids of the people whose sessions' grants this process
	// ended (a sign-out, a revocation, a link lost), so what the control plane keeps of them in memory
	// goes with them (#2099).
	PeopleSignedOut func(people []int64)
	// JobAttach opens a terminal in a running job's VM for the person who triggered its
	// run (#533, ADR-038), by the lease; nil serves none.
	JobAttach AttachSource
	// Browsers opens a running browser session's CDP for an application's key (#1022);
	// nil serves no CDP route.
	Browsers CDPSource
	// Views opens a running browser session's live view by a token its application
	// minted (#1022), and says where its viewer page may be framed (#1026); nil serves
	// no view route and no viewer page.
	Views ViewSource
	// EgressProbes records the address a browser session's start measured (#1565,
	// server.browsers.egress_probe); nil serves no probe route.
	EgressProbes EgressProbes
	// ViewBandwidth is each live view's budget, in bytes a second (server.browsers'
	// view_bandwidth), and EdgeViewBandwidth every view's together (edge_view_bandwidth, #1346),
	// no less than one view's; both required with Views.
	ViewBandwidth, EdgeViewBandwidth int64
	// Tokens, when set, is the edge's authorisation server and MCP endpoint
	// (#517); nil serves neither.
	Tokens *TokenOptions
	// Applications, when set, accepts applications' keys on the API (#1025); nil
	// answers one as a bearer token nobody vouches for.
	Applications *ApplicationOptions
	// ApplicationsOnly is an edge no person signs in to, whose one credential is an
	// application's key: `billet dev browsers`' (#1031), which internal/app sets for that
	// command alone. It takes Applications, and no GitHub, issuer, token or preview.
	ApplicationsOnly bool
	// Now is the clock; Log where the edge says what it did.
	Now func() time.Time
	Log *slog.Logger
}

// Server is the edge: its handler, and the loops that end what revocation and
// expiry take back and forget what retention allows.
type Server struct {
	// activity is what the edge has served, for the idle stop (#2256).
	activity activity
	// heldBatch is how many ids in use one reconciliation read takes (#1114):
	// heldBatch, which a test lowers to read row by row.
	heldBatch int
	opts      Options
	cookies   webauth.Cookies
	// base is the edge's own life: every grant derives from it, so stopping the
	// edge ends every request it authorised.
	base context.Context //nolint:containedctx // the edge's own life, which every grant derives from (ADR-017)
	// sealKey authenticates the sign-in cookie. Drawn per process, so a sign-in
	// begun before a restart is begun again, which costs one redirect.
	sealKey []byte

	mu   sync.Mutex
	live map[string]*live
	// gen counts what this process has invalidated for a session's or a person's
	// sake (a link, an unlink, a revocation, an end), under mu, and invalidations
	// names the newest of them: a request that read its session's row before one
	// that concerns it builds no grant from it.
	gen           uint64
	invalidated   map[string]invalidation
	prunedThrough uint64
	// invalidatedPruneAt and seenPruneAt are the sizes at which each map is next
	// pruned: twice what it held after the last prune.
	invalidatedPruneAt, seenPruneAt int
	// barred names, under mu, the sessions whose link this process could not
	// confirm, until when: none is served again by this process, whether or not
	// its end reached the ledger. A restart forgets them, and reads a row whose
	// write has long since resolved.
	barred map[string]time.Time
	// seen names, under mu, the ended sessions this process has already observed,
	// and when, so an end is recorded the first time it is seen and never again.
	seen map[string]time.Time
	// unsettled names, under mu, the people (subjectKey) a link of whose outcome is
	// unknown left unsettled, with the sessions whose end is still to be written:
	// none of their sessions is served until each write the ledger orders behind
	// such a link succeeds. settleEvery is how often that write is
	// tried again.
	unsettled   map[string]map[string]bool
	settleEvery time.Duration
	sf          singleflight.Group

	// app is the app the binary carries (#519), which the edge serves at its origin.
	app webApp

	previews previews
	attaches attaches
	cdps     cdps
	views    views
	// viewerReading is the slots of the viewer page's reads of the ledger (#1026), and
	// viewerWait each read's bound, viewerReadWait, which a test shortens.
	// viewerSDK is the SDK as this edge serves it, its own origin written into it.
	viewerSDK     []byte
	viewerReading chan struct{}
	viewerWaiting chan struct{}
	// viewerMinting is the places of mints' reads of origins (#1345), apart from the page's.
	viewerMinting chan struct{}
	viewerWait    time.Duration
	viewerKept    viewerCache
	// probing is the places of the egress probe's records (#1565), which anybody may ask for.
	probing chan struct{}
	// codes and devices are the authorisation server's approvals waiting to be
	// exchanged, and inflight the token grants of requests being served.
	codes    codeBook
	devices  deviceBook
	inflight inflight
	// keys is the grants held under applications' keys (#1025), which the watch
	// ends when a key is revoked; touched is when this process last recorded each
	// key's use, and touching the slots of those writes.
	keys     inflight
	uses     keyUses
	touchMu  sync.Mutex
	touched  map[string]time.Time
	touching chan struct{}
	// lost is when GitHub last ended each person's access, by GitHub's id: a grant
	// made, or an approval given, before it is refused, whether or not the ledger
	// could be written then.
	lostMu sync.Mutex
	// accountGates are the locks a link of a GitHub account holds from its loss
	// check through its ledger write, which recording the account's loss takes
	// too: a loss is recorded before a link's check or after its commit, never
	// between. A fixed stripe chosen by the id's hash, so they cost nothing per
	// account; two accounts sharing one only wait on each other.
	accountGates [64]sync.Mutex
	lost         map[string]time.Time
	endedHere    map[string]time.Time

	pendMu        sync.Mutex
	pendingPeople map[string]pendingEnd
	pendingGrants map[string]pendingEnd
	grantsFirst   bool

	// authenticatedHook, nil outside a test, runs after each authentication of a
	// request, where a test stages a grant ending before the request is served.
	authenticatedHook func()
}

// New builds the edge. base is the edge's own life.
func New(base context.Context, o Options) (*Server, error) {
	switch {
	case o.Origin == "" || o.Store == nil || o.API == nil || o.Now == nil || o.Log == nil:
		return nil, errors.New("edge: an origin, a session store, an API, a clock and a log are required")
	case o.Lifetime <= 0 || o.Recheck <= 0:
		return nil, errors.New("edge: a session lifetime and a recheck are required")
	case o.ApplicationsOnly && (o.Applications == nil || o.GitHub != nil || len(o.Issuers) > 0 || o.Tokens != nil ||
		o.Previews != nil):
		return nil, errors.New("edge: an edge for applications alone takes their keys and nothing a person " +
			"signs in with")
	case !o.ApplicationsOnly && o.GitHub == nil && len(o.Issuers) == 0:
		return nil, errors.New("edge: nothing to sign anybody in with")
	case o.Previews != nil && (o.Previews.Domain == "" || o.Previews.Parse == nil || o.Previews.Origin == nil ||
		o.Previews.Source == nil):
		return nil, errors.New("edge: previews need a domain, a parse, an origin and a source")
	case o.Tokens != nil && (o.Tokens.Store == nil || o.Tokens.RefreshLifetime <= 0 || o.GitHub == nil):
		return nil, errors.New("edge: tokens need a store, a refresh lifetime and GitHub sign-in")
	case o.Applications != nil && o.Applications.Store == nil:
		return nil, errors.New("edge: applications' keys need a store")
	case o.Views != nil && (o.ViewBandwidth <= 0 || o.EdgeViewBandwidth < o.ViewBandwidth):
		return nil, errors.New("edge: live views need a bandwidth, and every view's together no less than one's")
	}

	app, err := appRoutesOf()
	if err != nil {
		return nil, err
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("edge: draw the sign-in key: %w", err)
	}

	budget := o.ViewBandwidth

	// THE SDK NAMES THIS EDGE, or the edge serves no views: one that named none would hand
	// a token to any viewer of the right shape.
	var sdk []byte
	if o.Views != nil {
		var err error
		if sdk, err = sdkFor(o.Origin); err != nil {
			return nil, err
		}
	}

	return &Server{opts: o, cookies: webauth.Cookies{Secure: o.Secure}, base: base, sealKey: key, app: app,
		heldBatch: heldBatch, settleEvery: 2 * time.Second, touched: map[string]time.Time{}, touching: make(chan struct{}, touchesAtOnce),
		live: map[string]*live{}, previews: previews{codes: map[string]*previewCode{},
			sessions: map[string]*previewSession{}, slots: make(chan struct{}, previewStreamsAll),
			authorizing: make(chan struct{}, previewAuthorizing), inflight: map[string]int{},
			tickets: map[string]*brokerTicket{}, ticketsInflight: map[string]int{}},
		attaches: attaches{byOwner: map[string]int{}, slots: make(chan struct{}, attachAll),
			recheckWait: attachRecheckWait},
		cdps: cdps{byApp: map[string]int{}, slots: make(chan struct{}, cdpAll), wait: cdpHandshakeWait},
		views: views{byApp: map[string]int{}, slots: make(chan struct{}, viewAll), frameWait: viewWriteWait,
			admitWait: viewAdmitWait, startPoll: viewStartPoll, startTell: viewStartTell, budget: budget, pauseCap: viewPauseCap,
			edge:  &sharedPace{p: pace{rate: float64(o.EdgeViewBandwidth), cap: viewPauseCap}},
			input: viewInputBandwidth, shares: map[string]*appShare{}, edgeRate: float64(o.EdgeViewBandwidth)},
		viewerReading: make(chan struct{}, viewerReads), viewerWaiting: make(chan struct{}, viewerWaiters),
		viewerMinting: make(chan struct{}, viewerMints),
		viewerWait:    viewerReadWait, viewerSDK: sdk, probing: make(chan struct{}, egressProbing)}, nil
}

// route is one route the edge may serve: its pattern, whether this edge serves it, and its
// handler. edgeRoutes is the one list of them, which Handler mounts and a test holds the
// operator's route table to.
type route struct {
	pattern string
	on      func(*Server) bool
	handler func(*Server) http.Handler
}

func always(*Server) bool { return true }

func (s *Server) attachOn() bool    { return s.opts.Attach != nil }
func (s *Server) jobAttachOn() bool { return s.opts.JobAttach != nil }
func (s *Server) cdpOn() bool       { return s.opts.Browsers != nil }
func (s *Server) viewsOn() bool     { return s.opts.Views != nil }

func (s *Server) egressProbesOn() bool { return s.opts.EgressProbes != nil }
func (s *Server) mcpOn() bool          { return s.tokensOn() && s.opts.Tokens.MCP != nil }
func (s *Server) previewsOn() bool     { return s.opts.Previews != nil }

var edgeRoutes = []route{
	// A BROWSER AT THE EDGE'S ORIGIN, and nothing below it: sent to sign in, or given the app
	// (#1580, #519). Any other path that is no route stays a 404; the app's other client routes
	// are its router's, mounted beside these (Handler).
	{"GET /{$}", always, func(s *Server) http.Handler { return postsItself(s.appPage) }},
	// THE APP'S FILES, where Expo's export writes them: its bundles and its images.
	{"GET " + appBundles + "{path...}", always, func(s *Server) http.Handler { return http.HandlerFunc(s.appFile) }},
	{"GET " + appAssets + "{path...}", always, func(s *Server) http.Handler { return http.HandlerFunc(s.appFile) }},
	// AND WHAT INSTALLS IT, to anyone: its manifest and icons alone (#519).
	{"GET " + appInstall + "{name}", always, func(s *Server) http.Handler { return http.HandlerFunc(s.installFile) }},
	{"GET /healthz", always, func(*Server) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			api.WriteBody(w, []byte("ok\n"))
		})
	}},
	{"GET /api/v1/openapi.json", always, func(s *Server) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			api.WriteBody(w, s.opts.Schema)
		})
	}},
	{"/api/v1/", always, func(s *Server) http.Handler {
		return s.keyUsesInFlight(s.authenticated(s.countKeyUses(s.keepingViewer(s.opts.API)), resourceAPI))
	}},

	// ATTACH, AHEAD OF THE API, behind its authentication: an upgrade the API's
	// document cannot describe, decided by the API's own rule (ADR-040).
	{"/api/v1/workspaces/{id}/attach", (*Server).attachOn, func(s *Server) http.Handler {
		return s.attachGate(s.authenticated(s.attachTo(workspaceTerminal), resourceAPI))
	}},
	// A JOB'S VM'S TERMINAL, the same way, for the person who triggered its run (#533).
	{"/api/v1/jobs/{lease}/attach", (*Server).jobAttachOn, func(s *Server) http.Handler {
		return s.attachGate(s.authenticated(s.attachTo(jobTerminal), resourceAPI))
	}},

	// A BROWSER SESSION'S CDP, AHEAD OF THE API, behind its authentication: an upgrade
	// whose bytes the edge carries and never reads (#1022).
	{"/api/v1/browser/sessions/{id}/cdp", (*Server).cdpOn, func(s *Server) http.Handler {
		return s.keyUsesInFlight(s.cdpGate(s.authenticated(s.countKeyUses(http.HandlerFunc(s.cdp)), resourceAPI)))
	}},

	// A BROWSER SESSION'S LIVE VIEW, AHEAD OF THE API and outside its authentication: its
	// one credential is the token it offers, which the view reads itself (#1022).
	{"/api/v1/browser/sessions/{id}/view", (*Server).viewsOn, func(s *Server) http.Handler {
		return s.viewGate(http.HandlerFunc(s.view))
	}},
	// A SESSION'S EGRESS PROBE, anonymous: its one credential is the probe it presents, and what
	// it records is the address the edge saw (#1565).
	{"POST /browser/egress-probe", (*Server).egressProbesOn, func(s *Server) http.Handler {
		return http.HandlerFunc(s.egressProbe)
	}},
	// ITS PAGE, outside the API and anonymous: the token is handed to it afterwards
	// (#1026, ADR-050).
	{"GET /browser/sessions/{id}/live", (*Server).viewsOn, func(s *Server) http.Handler {
		return http.HandlerFunc(s.viewerPage)
	}},
	{"GET /browser/live-view/{file}", (*Server).viewsOn, func(s *Server) http.Handler {
		return http.HandlerFunc(s.viewerFile)
	}},

	{"GET /auth/github/start", always, func(s *Server) http.Handler { return approval(s.githubStart) }},
	{"GET /auth/github/callback", always, func(s *Server) http.Handler { return approval(s.githubCallback) }},
	{"GET /auth/oidc/{name}/start", always, func(s *Server) http.Handler { return approval(s.oidcStart) }},
	{"GET /auth/oidc/{name}/callback", always, func(s *Server) http.Handler { return approval(s.oidcCallback) }},
	{"POST /auth/sign-out", always, func(s *Server) http.Handler { return http.HandlerFunc(s.signOut) }},

	// LINKING ONLY WHERE IT CAN HAPPEN: the sign-in App proves the account, and an
	// issuer must allow it.
	{"GET /auth/link/github", (*Server).linksOn, func(s *Server) http.Handler { return postsItself(s.linkPage) }},
	{"POST /auth/link/github", (*Server).linksOn, func(s *Server) http.Handler { return postsItself(s.linkStart) }},
	{"POST /auth/link/github/remove", (*Server).linksOn, func(s *Server) http.Handler {
		return postsItself(s.unlink)
	}},

	// THE AUTHORISATION SERVER AND MCP ONLY WHEN ASKED FOR (server.edge.tokens): their
	// anonymous routes never appear on an edge that did not configure them. THE ROUTES A
	// CLIENT CALLS WITHOUT A COOKIE answer any origin, for a client that runs in a browser:
	// none reads a cookie or acts on one.
	{"/.well-known/oauth-authorization-server", (*Server).tokensOn, func(s *Server) http.Handler {
		return anyOrigin(http.HandlerFunc(s.authServerMetadata))
	}},
	{"/.well-known/oauth-protected-resource/api/v1", (*Server).tokensOn, func(s *Server) http.Handler {
		return anyOrigin(s.resourceMetadata(resourceAPI, "billet control plane API"))
	}},
	{"/oauth/register", (*Server).tokensOn, func(s *Server) http.Handler { return anyOrigin(http.HandlerFunc(s.register)) }},
	{"/oauth/token", (*Server).tokensOn, func(s *Server) http.Handler { return anyOrigin(http.HandlerFunc(s.tokenEndpoint)) }},
	{"/oauth/revoke", (*Server).tokensOn, func(s *Server) http.Handler { return anyOrigin(http.HandlerFunc(s.revokeToken)) }},
	{"GET /oauth/authorize", (*Server).tokensOn, func(s *Server) http.Handler { return approval(s.authorizeGet) }},
	{"POST /oauth/authorize", (*Server).tokensOn, func(s *Server) http.Handler { return approval(s.authorizePost) }},
	{"POST /oauth/device_authorization", (*Server).tokensOn, func(s *Server) http.Handler {
		return http.HandlerFunc(s.deviceAuthorization)
	}},
	{"GET /oauth/device", (*Server).tokensOn, func(s *Server) http.Handler { return approval(s.deviceGet) }},
	{"POST /oauth/device", (*Server).tokensOn, func(s *Server) http.Handler { return approval(s.devicePost) }},
	{"/.well-known/oauth-protected-resource/mcp", (*Server).mcpOn, func(s *Server) http.Handler {
		return anyOrigin(s.resourceMetadata(resourceMCP, "billet workspaces (MCP)"))
	}},
	{"/mcp", (*Server).mcpOn, func(s *Server) http.Handler { return s.authenticated(s.opts.Tokens.MCP, resourceMCP) }},

	// A PREVIEW'S HAND-OFF AND AN APPLICATION'S SIGN-IN BROKER, where previews are served.
	{"GET /previews/authorize", (*Server).previewsOn, func(s *Server) http.Handler {
		return http.HandlerFunc(s.previewAuthorize)
	}},
	{"GET " + BrokerCallbackPath, (*Server).previewsOn, func(s *Server) http.Handler {
		return http.HandlerFunc(s.brokerCallback)
	}},
}

// Handler is the edge's routes, each behind the edge's headers and limits.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	for _, rt := range edgeRoutes {
		if rt.on(s) {
			mux.Handle(rt.pattern, rt.handler(s))
		}
	}

	// THE APP'S CLIENT ROUTES, its router's (#519), each held apart from the edge's own when
	// the edge was built (loadApp).
	for _, p := range s.appPageRoutes() {
		mux.Handle("GET "+p, postsItself(s.appPage))
	}

	guarded := s.guarded(mux)
	if !s.previewsOn() {
		return s.counted(guarded)
	}

	// A PREVIEW'S HOST IS THE ONE PLACE A HOST DECIDES ANYTHING: a request naming a
	// preview goes to its guest and never to the control plane's routes, outside their
	// headers and bounds, which are the control plane's own. Every other request is the
	// control plane's whatever its Host says.
	return s.counted(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.routePreview(w, r) {
			return
		}

		guarded.ServeHTTP(w, r)
	}))
}

// maxRequestBody bounds what the edge reads of a request: none of its routes
// takes more than a small form, but the few the API says read more
// (api.BodyLimit: a workspace secret's value).
const maxRequestBody = 64 << 10

// guarded is every response's headers and every request's bound.
func (s *Server) guarded(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		if s.opts.Secure {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		limit := int64(maxRequestBody)
		if n := api.BodyLimit(r.Method, r.URL.EscapedPath()); n > limit {
			limit = n
		}

		r.Body = http.MaxBytesReader(w, r.Body, limit)

		// WHERE IT CAME FROM, as this edge saw it, carried for the audit (#1029): a proxy's
		// address where one stands in front, since no forwarded header is trusted.
		next.ServeHTTP(w, r.WithContext(application.WithSource(r.Context(), requestSource(r))))
	})
}

// requestSource is the address a request came from, as an IP address billet writes one:
// empty where the edge's peer is no IP address (a Unix socket's, in a test).
func requestSource(r *http.Request) string {
	addr, err := netip.ParseAddr(requestAddress(r))
	if err != nil {
		return ""
	}

	return addr.Unmap().WithZone("").String()
}

// approval is a page a person approves on, or the sign-in they pass through on
// the way: it keeps its opener and sends its own origin, and every other route
// keeps the edge's stricter headers.
//
// A browser posting a form under no-referrer writes Origin: null (the Fetch
// standard's Origin header for a request not in cors mode), which the Origin
// check refuses, so no approval could ever be posted; same-origin still sends
// nothing to another site. And a client that opened the approval in a popup
// keeps its handle on it.
func approval(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cross-Origin-Opener-Policy", "unsafe-none")

		postsItself(next).ServeHTTP(w, r)
	})
}

// postsItself is a page whose own form posts back to the edge, and the post: it
// sends its own origin, as approval does, but keeps the edge's opener policy,
// since no client opens it in a popup to keep a handle on (a GitHub link's pages,
// whose removal is person-wide).
func postsItself(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Referrer-Policy", "same-origin")

		next(w, r)
	})
}

// visibleScope is the scope of the repositories GitHub listed the person as seeing, each by its name
// and GitHub's ids, within what the deployment serves.
func visibleScope(repos []github.VisibleRepository, served webauth.Scope) webauth.Scope {
	rs := make([]webauth.Repository, 0, len(repos))
	for _, r := range repos {
		rs = append(rs, webauth.Repository{Name: r.FullName, ID: r.ID, OwnerID: r.OwnerID})
	}

	return webauth.NewScopeOf(nil, rs).Within(served)
}

// issuerScope is what an issuer's person may see: its grant, as last resolved to GitHub's ids, within
// what the deployment serves.
func (s *Server) issuerScope(issuer Issuer) webauth.Scope {
	scope, _ := s.issuerScopeGen(issuer)

	return scope
}

// issuerScopeGen is issuerScope and the generation of the resolution it was read from.
func (s *Server) issuerScopeGen(issuer Issuer) (webauth.Scope, uint64) {
	grant, gen := issuer.Grant, uint64(0)
	if s.opts.IssuerGrant != nil {
		grant, gen = s.opts.IssuerGrant(issuer.Route, grant)
	}

	return grant.Within(s.opts.Served), gen
}
