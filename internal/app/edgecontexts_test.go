package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/browserctl"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/openapi"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/webauth"
)

// ledgerNow is the ledger's clock in the edge's context tests, far from the API's.
var ledgerNow = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// contextsEdge is the API serving contexts from a real ledger, with two applications,
// each allowed one context.
type contextsEdge struct {
	api        *api.API
	app, other alloc.Application
}

func newContextsEdge(t *testing.T) *contextsEdge {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	// THE LEDGER'S CLOCK IS NOT THE API'S, so an answer says whose time it carries.
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 32 * config.GiB}, nil,
		alloc.WithClock(func() time.Time { return ledgerNow }))
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	e := &contextsEdge{}

	for i, owner := range []int64{4242, 4243} {
		made, err := a.CreateApplication(t.Context(), alloc.NewApplication{Name: "app-" + string(rune('a'+i)),
			Owner:    alloc.ApplicationOwner{ID: owner, Login: "acme", Type: "Organization"},
			Quotas:   application.Quotas{Contexts: 1, ConcurrentSessions: 3, SessionsPerMinute: 30},
			Ceilings: application.Quotas{Contexts: 10, ConcurrentSessions: 10, SessionsPerMinute: 60},
			By:       "operator ops"})
		if err != nil {
			t.Fatalf("CreateApplication: %v", err)
		}

		if i == 0 {
			e.app = made
		} else {
			e.other = made
		}
	}

	e.api, err = api.New(nil, nil, nil, nil, time.Now, api.WithContexts(&edgeContexts{a: a}))
	if err != nil {
		t.Fatal(err)
	}

	return e
}

// send is one request of application app's key, answered with its status and body.
func (e *contextsEdge) send(t *testing.T, app alloc.Application, method, target, body string) (int, string) {
	t.Helper()

	g := webauth.NewApplicationGrant(t.Context(), webauth.Principal{Kind: webauth.KindApplication,
		Issuer: webauth.IssuerApplication, Subject: "backend", ApplicationID: app.ID,
		KeyID: strings.Repeat("0", 31) + "8"}, []string{webauth.ScopeBrowserContexts}, time.Time{})
	t.Cleanup(g.End)

	req := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	req = req.WithContext(webauth.WithGrant(req.Context(), g))
	rec := httptest.NewRecorder()
	e.api.ServeHTTP(rec, req)

	// EVERY ANSWER IS THE DOCUMENT'S, as the API's own tests hold theirs.
	pattern, _, _ := strings.Cut(target, "?")
	if rest, ok := strings.CutPrefix(pattern, "/api/v1/browser/contexts/"); ok && rest != "" {
		pattern = "/api/v1/browser/contexts/{id}"
		if strings.HasSuffix(rest, "/runs") {
			pattern += "/runs"
		}
	}

	if err := openapi.Validate(api.Schema, method, pattern, rec.Code, rec.Body.Bytes()); err != nil {
		t.Errorf("%s %s answered %d with what the document does not describe: %v\n%s", method, target, rec.Code,
			err, rec.Body)
	}

	return rec.Code, rec.Body.String()
}

// A CONTEXT'S ROUTES ARE THE LEDGER'S RULES IN THE API'S WORDS: a creation records the
// identity its sessions will ask, an external id the application has is 409 naming its
// context, the contexts quota is 429 naming it, a deleted context frees its place, and
// another application's context is one that does not exist.
func TestAContextsRoutesAreTheLedgersRules(t *testing.T) {
	t.Parallel()

	e := newContextsEdge(t)

	// AN IDENTITY IS GIVEN WHOLE, as a session's start takes it.
	id := browserctl.DefaultIdentity()
	id.Locale, id.Languages = "fr-FR", []string{"fr-FR", "fr"}

	chosen, err := json.Marshal(id.Chosen())
	if err != nil {
		t.Fatal(err)
	}

	code, body := e.send(t, e.app, http.MethodPost, "/api/v1/browser/contexts",
		`{"external_id": "user-1", "identity": `+string(chosen)+`}`)
	if code != http.StatusCreated {
		t.Fatalf("create answered %d %s", code, body)
	}

	var made api.BrowserContextResponse
	if err := json.Unmarshal([]byte(body), &made); err != nil {
		t.Fatal(err)
	}

	if made.Status != "empty" || made.Identity["locale"] != "fr-FR" || made.GuestReport != nil || made.Ready != nil {
		t.Errorf("a new context reads %+v, want empty, its chosen locale and no guest report", made)
	}

	for name, tc := range map[string]struct {
		body   string
		code   apiwire.ErrorCode
		words  string
		status int
	}{
		"its external id again": {`{"external_id": "user-1"}`, api.CodeContextExists, `"context_id":"` + made.ID + `"`,
			http.StatusConflict},
		"past its quota": {`{"external_id": "user-2"}`, api.CodeQuotaExceeded, `"quota":"contexts"`,
			http.StatusTooManyRequests},
		"stealth": {`{"external_id": "user-2", "stealth": true}`, api.CodeBadRequest, "stealth is not offered",
			http.StatusBadRequest},
		"an external id sent malformed": {"{\"external_id\": \"user-\xff\"}", api.CodeBadRequest,
			"replacement character", http.StatusBadRequest},
		"an identity no browser takes": {`{"external_id": "user-2", "identity": {"nope": 1}}`, api.CodeBadRequest,
			"the identity is not one JSON object of a browser's chosen fields", http.StatusBadRequest},
	} {
		code, body := e.send(t, e.app, http.MethodPost, "/api/v1/browser/contexts", tc.body)
		if code != tc.status || !strings.Contains(body, `"code":"`+string(tc.code)+`"`) || !strings.Contains(body, tc.words) {
			t.Errorf("%s: answered %d %s, want %d %s carrying %q", name, code, body, tc.status, tc.code, tc.words)
		}

		if strings.Contains(body, "nope") {
			t.Errorf("%s: the refusal quotes the request: %s", name, body)
		}
	}

	if code, body := e.send(t, e.app, http.MethodGet, "/api/v1/browser/contexts?external_id=user-1", ""); code !=
		http.StatusOK || !strings.Contains(body, `"id":"`+made.ID+`"`) {
		t.Errorf("a lookup by external id answered %d %s", code, body)
	}

	// ITS RUNS ARE ITS APPLICATION'S, read from the ledger (#1565): none yet, and another's none at all.
	if code, body := e.send(t, e.app, http.MethodGet, "/api/v1/browser/contexts/"+made.ID+"/runs", ""); code !=
		http.StatusOK || !strings.Contains(body, `"runs":[]`) || strings.Contains(body, "next_cursor") {
		t.Errorf("a new context's runs answered %d %s", code, body)
	}

	if code, body := e.send(t, e.other, http.MethodGet, "/api/v1/browser/contexts/"+made.ID+"/runs", ""); code !=
		http.StatusNotFound {
		t.Errorf("another application's context's runs answered %d %s", code, body)
	}

	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		if code, body := e.send(t, e.other, method, "/api/v1/browser/contexts/"+made.ID, ""); code !=
			http.StatusNotFound {
			t.Errorf("%s of another application's context answered %d %s", method, code, body)
		}
	}

	if code, body := e.send(t, e.other, http.MethodGet, "/api/v1/browser/contexts?external_id=user-1", ""); code !=
		http.StatusOK || !strings.Contains(body, `"contexts":[]`) {
		t.Errorf("another application's lookup of the external id answered %d %s", code, body)
	}

	code, body = e.send(t, e.app, http.MethodDelete, "/api/v1/browser/contexts/"+made.ID, "")
	if code != http.StatusOK || !strings.Contains(body, `"deleted_at":"2026-06-01T12:00:00Z"`) {
		t.Fatalf("delete answered %d %s", code, body)
	}

	if code, body := e.send(t, e.app, http.MethodGet, "/api/v1/browser/contexts/"+made.ID, ""); code !=
		http.StatusNotFound {
		t.Errorf("a deleted context answered %d %s", code, body)
	}

	if code, body := e.send(t, e.app, http.MethodPost, "/api/v1/browser/contexts",
		`{"external_id": "user-1"}`); code != http.StatusCreated {
		t.Errorf("a deleted context's external id and place were not freed: %d %s", code, body)
	}
}

// A CONTEXT'S REFUSAL OF A START IS THE API'S OWN, from the ledger's and the controller's
// errors as they come, wrapped or joined with the capacity a start also missed: the wait a
// save in flight takes is carried whole.
func TestAContextsStartRefusalIsTheAPIsWord(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		err  error
		want error
	}{
		"contexts not kept": {fmt.Errorf("browserctl: %w", browserctl.ErrContextsNotConfigured),
			api.ErrContextsNotOffered},
		"no such context": {fmt.Errorf("alloc: %w", alloc.ErrBrowserContextNotFound), api.ErrNoContext},
		"its writer holds it": {errors.Join(alloc.ErrNoCapacity, alloc.ErrContextLocked),
			api.ErrContextLocked},
	} {
		if got := startRefusal(tc.err); !errors.Is(got, tc.want) {
			t.Errorf("%s: startRefusal = %v, want %v", name, got, tc.want)
		}
	}

	saving := errors.Join(alloc.ErrNoCapacity,
		fmt.Errorf("browserctl: %w", &alloc.ContextNotReady{RetryAfter: 3 * time.Second, HostAway: true}))

	notReady, ok := errors.AsType[*api.ContextNotReady](startRefusal(saving))
	if !ok || notReady.RetryAfter != 3*time.Second || !notReady.HostAway {
		t.Errorf("a start mid-save = %+v, want api.ContextNotReady waiting 3s for its host", notReady)
	}
}

// A CONTEXT'S VIEW CARRIES ITS LAST ADDRESS AS THE LEDGER READ IT (#1565), its saver's.
func TestAContextsViewCarriesItsLastAddress(t *testing.T) {
	t.Parallel()

	egress := &browser.ContextEgress{Session: "s1", Egress: browser.EgressMeasured, Address: "9.9.9.9"}

	v, err := contextView(alloc.BrowserContextView{Context: browser.Context{ID: "c1", Chosen: `{"locale":"en-US"}`},
		Egress: egress})
	if err != nil || v.Egress != egress {
		t.Errorf("the view carries %+v, %v; want the ledger's last address", v.Egress, err)
	}
}

// A RE-LOGIN REPORT OF AN APPLICATION REMOVED IS ONE THAT DOES NOT STAND (#1565): the API's word,
// 401, never could-not-tell; and a standing one's is answered.
func TestAReloginReportOfARemovedApplicationIsTheAPIsWord(t *testing.T) {
	t.Parallel()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 32 * config.GiB}, nil,
		alloc.WithClock(func() time.Time { return ledgerNow }))
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	app, err := a.CreateApplication(t.Context(), alloc.NewApplication{Name: "app-a",
		Owner:    alloc.ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas:   application.Quotas{Contexts: 1, ConcurrentSessions: 3, SessionsPerMinute: 30},
		Ceilings: application.Quotas{Contexts: 10, ConcurrentSessions: 10, SessionsPerMinute: 60},
		By:       "operator ops"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	e := &edgeContexts{a: a}

	if report, err := e.Relogins(t.Context(), app.ID, 7*24*time.Hour); err != nil || len(report.Counts) != 3 {
		t.Fatalf("a standing application's report answered %+v, %v", report, err)
	}

	if _, err := a.RemoveApplication(t.Context(), app.ID, "operator ops"); err != nil {
		t.Fatalf("RemoveApplication: %v", err)
	}

	if _, err := e.Relogins(t.Context(), app.ID, 7*24*time.Hour); !errors.Is(err, api.ErrNoApplication) {
		t.Errorf("a removed application's report answered %v; want api.ErrNoApplication", err)
	}
}

// tooManyRunsLedger is a ledger whose re-login report read past its bound.
type tooManyRunsLedger struct{ contextLedger }

func (tooManyRunsLedger) ReloginReport(context.Context, string, time.Duration) (browser.ReloginReport, error) {
	return browser.ReloginReport{}, fmt.Errorf("alloc: report: %w", alloc.ErrReloginTooManyRuns)
}

// A RE-LOGIN REPORT READ PAST ITS BOUND IS THE API'S COULD-NOT-TELL OF ITS OWN (#1565), never a bare
// ledger error.
func TestAReloginReportPastItsBoundIsTheAPIsWord(t *testing.T) {
	t.Parallel()

	e := &edgeContexts{a: tooManyRunsLedger{}}

	if _, err := e.Relogins(t.Context(), "app", time.Hour); !errors.Is(err, api.ErrReloginTooManyRuns) {
		t.Errorf("a report past its bound answered %v; want api.ErrReloginTooManyRuns", err)
	}
}
