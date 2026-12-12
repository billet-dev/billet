package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/webauth"
)

// fakeOrgRoles answers each organisation's role, or its error, and records what it was asked.
type fakeOrgRoles struct {
	mu    sync.Mutex
	roles map[string]github.OrgRole
	errs  map[string]error
	asked []string
}

func (f *fakeOrgRoles) OrgRoleOf(_ context.Context, _ github.UserToken, org string) (github.OrgRole, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.asked = append(f.asked, org)

	return f.roles[org], f.errs[org]
}

func orgAdminServer(t *testing.T, roles OrgRoles) *Server {
	t.Helper()

	srv, err := New(t.Context(), Options{Origin: origin, Secure: true, Lifetime: time.Hour, Recheck: time.Minute,
		Served: webauth.NewScope([]string{"Acme", "globex", "initech"}, []string{"umbrella/api"}),
		Store:  newMemStore(time.Now), GitHub: &fakeGitHub{}, OrgRoles: roles, API: newWhoAPI(), Schema: []byte(`{}`),
		Now: time.Now, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return srv
}

// A PERSON'S OWNERSHIP IS ASKED OF EVERY ORGANISATION THE DEPLOYMENT SERVES WHOLE (#519 phase 5d),
// and of nothing else: the ones they own recorded, an answer that did not come could-not-tell
// beside them, and nothing asked where the deployment does not opt in.
func TestAPersonsOwnershipIsAskedOfEveryOrganisationServedWhole(t *testing.T) {
	t.Parallel()

	roles := &fakeOrgRoles{roles: map[string]github.OrgRole{"acme": github.OrgAdmin, "globex": github.OrgMember},
		errs: map[string]error{"initech": errors.New("403: Resource not accessible by integration")}}
	got := orgAdminServer(t, roles).orgAdminOf(t.Context(), github.UserToken{Access: "gho_x"})

	if want := []string{"acme", "globex", "initech"}; !slices.Equal(roles.asked, want) {
		t.Errorf("asked %v, want every organisation served whole, lower-cased, and no single repository's owner",
			roles.asked)
	}
	if !got.Asked || got.Known || !slices.Equal(got.Of, []string{"acme"}) {
		t.Errorf("ownership = %+v; want acme owned, asked, and could-not-tell for initech", got)
	}

	whole := &fakeOrgRoles{roles: map[string]github.OrgRole{"globex": github.OrgAdmin}}
	if got := orgAdminServer(t, whole).orgAdminOf(t.Context(), github.UserToken{Access: "gho_x"}); !got.Asked ||
		!got.Known || !slices.Equal(got.Of, []string{"globex"}) {
		t.Errorf("every answer came: %+v; want globex owned, known", got)
	}

	if got := orgAdminServer(t, nil).orgAdminOf(t.Context(), github.UserToken{Access: "gho_x"}); got.Asked ||
		got.Known || len(got.Of) != 0 {
		t.Errorf("not opted in: %+v; want nothing asked", got)
	}
}

// THE SIGN-IN AND EVERY RECHECK ASK IT, and the request's grant carries what they were told
// (#519 phase 5d): an owner at the sign-in, kept within the recheck, no longer one after it once
// GitHub says so, and could-not-tell once GitHub does not answer, with the session kept.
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

	roles.mu.Lock()
	roles.roles = map[string]github.OrgRole{"acme": github.OrgMember}
	roles.mu.Unlock()
	if got := admin(); got != "[acme] true true" {
		t.Errorf("within the recheck: %s; want what the sign-in was told", got)
	}

	r.clock.advance(6 * time.Minute)
	if got := admin(); got != "[] true true" {
		t.Errorf("after the recheck: %s; want no organisation owned", got)
	}

	roles.mu.Lock()
	roles.errs = map[string]error{"acme": errors.New("403")}
	roles.mu.Unlock()
	r.clock.advance(6 * time.Minute)
	if got := admin(); got != "[] true false" || !r.store.only().EndedAt.IsZero() {
		t.Errorf("a recheck GitHub did not answer: %s, ended %v; want could-not-tell and the session kept", got,
			r.store.only().EndedAt)
	}
}
