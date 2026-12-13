package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/webauth"
)

// fakeOrgRoles answers each organisation's role, or its error, and records what it was asked and
// with which token. An organisation it was given neither for is a test's mistake.
type fakeOrgRoles struct {
	mu     sync.Mutex
	roles  map[string]github.OrgRole
	errs   map[string]error
	asked  []string
	tokens []string
	// gate, when set, holds every answer until it is closed, and asking is told each time one
	// reaches it.
	gate, asking chan struct{}
}

func (f *fakeOrgRoles) OrgRoleOf(_ context.Context, t github.UserToken, org string) (github.OrgRole, error) {
	f.mu.Lock()
	gate, asking := f.gate, f.asking
	f.mu.Unlock()
	if gate != nil {
		asking <- struct{}{}
		<-gate
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.asked = append(f.asked, org)
	f.tokens = append(f.tokens, t.Access.Reveal())
	if err, ok := f.errs[org]; ok {
		return github.OrgRoleUnknown, err
	}
	role, ok := f.roles[org]
	if !ok {
		return github.OrgRoleUnknown, fmt.Errorf("the test gave no role for %s", org)
	}

	return role, nil
}

func (f *fakeOrgRoles) set(roles map[string]github.OrgRole, errs map[string]error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.roles, f.errs = roles, errs
}

func orgAdminServer(t *testing.T, roles OrgRoles, viewer func(int64) bool) *Server {
	t.Helper()

	srv, err := New(t.Context(), Options{Origin: origin, Secure: true, Lifetime: time.Hour, Recheck: time.Minute,
		Served: webauth.NewScope([]string{"Acme", "globex", "initech"}, []string{"umbrella/api"}),
		Store:  newMemStore(time.Now), GitHub: &fakeGitHub{}, OrgRoles: roles, FleetViewer: viewer,
		API: newWhoAPI(), Schema: []byte(`{}`), Now: time.Now, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return srv
}

// orgAdminFor is srv's ownership of the person, failing the test on a refusal of their token.
func orgAdminFor(t *testing.T, srv *Server, token github.UserToken, githubID int64) webauth.OrgAdmin {
	t.Helper()

	got, err := srv.orgAdminOf(t.Context(), token, githubID)
	if err != nil {
		t.Fatalf("orgAdminOf: %v", err)
	}

	return got
}

// A PERSON'S OWNERSHIP IS ASKED OF EVERY ORGANISATION THE DEPLOYMENT SERVES WHOLE (#519 phase 5d),
// with their own token, and of nothing else: the ones they own recorded; an answer that did not
// come, or a role that is neither member nor not, could-not-tell beside them; nothing asked where
// the deployment does not opt in, nor of a person it lists as a fleet viewer.
func TestAPersonsOwnershipIsAskedOfEveryOrganisationServedWhole(t *testing.T) {
	t.Parallel()

	person := github.UserToken{Access: "gho_person"}
	roles := &fakeOrgRoles{roles: map[string]github.OrgRole{"acme": github.OrgAdmin, "globex": github.OrgMember},
		errs: map[string]error{"initech": errors.New("403: Resource not accessible by integration")}}
	got := orgAdminFor(t, orgAdminServer(t, roles, nil), person, 1001)

	if want := []string{"acme", "globex", "initech"}; !slices.Equal(roles.asked, want) {
		t.Errorf("asked %v, want every organisation served whole, lower-cased, and no single repository's owner",
			roles.asked)
	}
	for _, tok := range roles.tokens {
		if tok != "gho_person" {
			t.Errorf("asked with %q, want the person's own token", tok)
		}
	}
	if !got.Asked || got.Known || !slices.Equal(got.Of, []string{"acme"}) || !slices.Equal(got.Unknown, []string{"initech"}) {
		t.Errorf("ownership = %+v; want acme owned, asked, and could-not-tell for initech alone", got)
	}

	whole := &fakeOrgRoles{roles: map[string]github.OrgRole{"acme": github.OrgNotMember, "globex": github.OrgAdmin,
		"initech": github.OrgMember}}
	if got := orgAdminFor(t, orgAdminServer(t, whole, nil), person, 1001); !got.Asked || !got.Known ||
		!slices.Equal(got.Of, []string{"globex"}) || len(got.Unknown) != 0 {
		t.Errorf("every answer came: %+v; want globex owned, known, nothing unknown", got)
	}

	// A ROLE THAT IS NO ANSWER, without an error, is could-not-tell, never not an owner.
	silent := &fakeOrgRoles{roles: map[string]github.OrgRole{"acme": github.OrgRoleUnknown, "globex": github.OrgMember,
		"initech": github.OrgMember}}
	if got := orgAdminFor(t, orgAdminServer(t, silent, nil), person, 1001); !got.Asked || got.Known ||
		len(got.Of) != 0 || !slices.Equal(got.Unknown, []string{"acme"}) {
		t.Errorf("an unknown role: %+v; want could-not-tell", got)
	}

	if got := orgAdminFor(t, orgAdminServer(t, nil, nil), person, 1001); got.Asked || got.Known ||
		len(got.Of) != 0 {
		t.Errorf("not opted in: %+v; want nothing asked", got)
	}

	refused := &fakeOrgRoles{roles: map[string]github.OrgRole{"acme": github.OrgAdmin},
		errs: map[string]error{"globex": github.ErrSignInAgain}}
	if got, err := orgAdminServer(t, refused, nil).orgAdminOf(t.Context(), person, 1001); !errors.Is(err,
		github.ErrSignInAgain) || got.Asked || len(got.Of) != 0 {
		t.Errorf("a refused token: %+v, %v; want ErrSignInAgain and nothing of what was read", got, err)
	}

	listed := &fakeOrgRoles{roles: whole.roles}
	viewer := func(id int64) bool { return id == 1001 }
	if got := orgAdminFor(t, orgAdminServer(t, listed, viewer), person, 1001); got.Asked ||
		len(listed.asked) != 0 {
		t.Errorf("a listed viewer: %+v, asked %v; want nothing asked", got, listed.asked)
	}
	if got := orgAdminFor(t, orgAdminServer(t, listed, viewer), person, 1002); !got.Asked ||
		len(listed.asked) != 3 {
		t.Errorf("another person: %+v, asked %v; want every organisation asked", got, listed.asked)
	}
}

// THE SIGN-IN AND EVERY RECHECK ASK IT, and the request's grant carries what they were told
// (#519 phase 5d): an owner at the sign-in, kept within the recheck, no longer one after it once
// GitHub says so, with every request the old ownership authorised ended; and could-not-tell once
// GitHub does not answer, with the session kept.
func TestTheSignInAndEveryRecheckAskAPersonsOwnership(t *testing.T) {
	t.Parallel()

	roles := &fakeOrgRoles{roles: map[string]github.OrgRole{"acme": github.OrgAdmin}}
	r := newRig(t, nil)
	r.orgRoles = roles
	r.restart(t.Context(), r.clock.Now)
	b := r.signIn()

	admin := func() string {
		t.Helper()

		rec := r.do(http.MethodGet, "/api/v1/x", b.send)
		if rec.Code != http.StatusOK {
			t.Fatalf("a request: %d %s", rec.Code, rec.Body)
		}
		var got struct {
			OrgAdmin struct {
				Of           []string
				Asked, Known bool
			} `json:"org_admin"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}

		return fmt.Sprintf("%v %v %v", got.OrgAdmin.Of, got.OrgAdmin.Asked, got.OrgAdmin.Known)
	}

	if got := admin(); got != "[acme] true true" {
		t.Fatalf("after the sign-in: %s; want acme owned, asked and known", got)
	}

	// A REQUEST THE OWNERSHIP AUTHORISED, held open across the recheck that loses it.
	held := make(chan int, 1)
	go func() { held <- r.do(http.MethodGet, "/api/v1/wait", b.send).Code }()
	<-r.api.entered

	roles.set(map[string]github.OrgRole{"acme": github.OrgMember}, nil)
	if got := admin(); got != "[acme] true true" {
		t.Errorf("within the recheck: %s; want what the sign-in was told", got)
	}

	r.clock.advance(6 * time.Minute)
	if got := admin(); got != "[] true true" {
		t.Errorf("after the recheck: %s; want no organisation owned", got)
	}
	select {
	case <-r.api.ended:
	case <-time.After(10 * time.Second):
		t.Fatal("a request the lost ownership authorised is still running")
	}
	<-held

	roles.set(nil, map[string]error{"acme": errors.New("403")})
	r.clock.advance(6 * time.Minute)
	if got := admin(); got != "[] true false" || !r.store.only().EndedAt.IsZero() {
		t.Errorf("a recheck GitHub did not answer: %s, ended %v; want could-not-tell and the session kept", got,
			r.store.only().EndedAt)
	}

	roles.set(nil, map[string]error{"acme": github.ErrSignInAgain})
	r.clock.advance(6 * time.Minute)
	if rec := r.do(http.MethodGet, "/api/v1/x", b.send); rec.Code != http.StatusUnauthorized ||
		codeOf(rec) != "sign_in_again" || r.store.only().EndedAt.IsZero() {
		t.Errorf("a recheck GitHub refused the token for: %d %s, ended %v; want 401 sign_in_again and the session "+
			"ended", rec.Code, rec.Body, r.store.only().EndedAt)
	}
}

// A REQUEST THAT ARRIVES WHILE A RECHECK ASKS ABOUT OWNERSHIP WAITS FOR IT (#519 phase 5d): the
// recheck is not whole until the ownership is on the grant, so nobody is served the ownership it
// is replacing.
func TestARequestDuringTheOwnershipReadWaitsForIt(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		roles := &fakeOrgRoles{roles: map[string]github.OrgRole{"acme": github.OrgAdmin}}
		r := newRig(t, nil)
		r.orgRoles = roles
		r.restart(t.Context(), r.clock.Now)
		b := r.signIn()

		gate, asking := make(chan struct{}), make(chan struct{}, 4)
		released := false
		defer func() {
			if !released {
				close(gate)
			}
		}()
		roles.mu.Lock()
		roles.roles = map[string]github.OrgRole{"acme": github.OrgMember}
		roles.gate, roles.asking = gate, asking
		roles.mu.Unlock()
		r.clock.advance(6 * time.Minute)

		first := make(chan string, 1)
		go func() { first <- r.do(http.MethodGet, "/api/v1/x", b.send).Body.String() }()
		<-asking

		// EVERY GOROUTINE BLOCKED with the ownership read held: the second request has run as far
		// as it can, and has not been answered.
		second := make(chan string, 1)
		go func() { second <- r.do(http.MethodGet, "/api/v1/x", b.send).Body.String() }()
		synctest.Wait()
		select {
		case body := <-second:
			t.Fatalf("a request during the ownership read was answered before it: %s", body)
		default:
		}

		released = true
		close(gate)
		for _, body := range []string{<-first, <-second} {
			if !strings.Contains(body, `"org_admin":{"Of":null,"Asked":true,"Known":true,"Unknown":null}`) {
				t.Errorf("answered %s; want the ownership the recheck read", body)
			}
		}
	})
}

// A TOKEN GITHUB REFUSES WHILE OWNERSHIP IS ASKED AT A SIGN-IN REFUSES THE SIGN-IN (#519 phase 5d),
// as a refusal of the repositories' read does: no session is written.
func TestASignInWhoseTokenIsRefusedForOwnershipIsRefused(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	roles := &fakeOrgRoles{errs: map[string]error{"acme": github.ErrSignInAgain}}
	r.orgRoles = roles
	r.restart(t.Context(), r.clock.Now)

	start := r.do(http.MethodGet, "/auth/github/start?return=/jobs", nil)
	state := mustQuery(t, start.Header().Get("Location")).Get("state")
	signin := cookiesOf(start)["__Host-billet-signin"]
	cb := r.do(http.MethodGet, "/auth/github/callback?code=the-code&state="+url.QueryEscape(state),
		func(req *http.Request) { req.AddCookie(signin) })
	if cb.Code != http.StatusForbidden || codeOf(cb) != "forbidden" || len(roles.asked) == 0 ||
		cookiesOf(cb)["__Host-billet-session"] != nil || r.store.only() != nil {
		t.Errorf("a sign-in whose token was refused: %d %s, a session %v; want it refused, none written", cb.Code,
			cb.Body, r.store.only() != nil)
	}
}

// A RECHECK WHOSE SESSION WAS DROPPED WHILE OWNERSHIP WAS READ IS NOT ANSWERED AS RECHECKED
// (#519 phase 5d): taken out of what this process holds, its grant not yet ended, the grant it
// would serve still holds ownership nobody asked about again.
func TestARecheckWhoseSessionWasDroppedDuringTheOwnershipReadIsRefused(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		roles := &fakeOrgRoles{roles: map[string]github.OrgRole{"acme": github.OrgAdmin}}
		r := newRig(t, nil)
		r.orgRoles = roles
		r.restart(t.Context(), r.clock.Now)
		r.signIn()

		row := r.store.only()
		r.srv.mu.Lock()
		l := r.srv.live[row.ID]
		r.srv.mu.Unlock()

		gate, asking := make(chan struct{}), make(chan struct{}, 4)
		released := false
		defer func() {
			if !released {
				close(gate)
			}
		}()
		roles.mu.Lock()
		roles.gate, roles.asking = gate, asking
		roles.mu.Unlock()
		r.clock.advance(6 * time.Minute)

		got := make(chan *refusal, 1)
		go func() { got <- r.srv.recheck(t.Context(), row, l, r.clock.Now()) }()
		<-asking

		r.srv.mu.Lock()
		delete(r.srv.live, row.ID)
		r.srv.mu.Unlock()

		released = true
		close(gate)
		if refused := <-got; refused != refuseNoSession {
			t.Errorf("the recheck answered %+v; want refuseNoSession", refused)
		}
	})
}
