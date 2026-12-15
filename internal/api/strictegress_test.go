package api_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/webauth"
)

// AN APPLICATION MAKES ITS CONTEXT STRICT AND CLEARS ITS PIN WITH browser:contexts (#1565), as its key:
// each asked of the ledger in the key's application's name, by the key; a change naming nothing is
// refused; another application's context is one that does not exist; a key without the scope is
// refused before anything is asked; a control plane that measures nothing refuses strictness; and a
// ledger that did not answer is could-not-tell.
func TestAnApplicationMakesItsContextStrictAndClearsItsPin(t *testing.T) {
	t.Parallel()

	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserContexts)
	by := application.ActorKey(wsID(7), wsID(8))
	own := "/api/v1/browser/contexts/" + wsID(30)

	c := twoApplicationsContexts()
	a := contextsAPI(t, c)

	code, body := send(t, a, g, http.MethodPatch, "/api/v1/browser/contexts/{id}", own, `{"strict_egress": true}`)
	if code != http.StatusOK || !strings.Contains(string(body), `"strict_egress":true`) {
		t.Fatalf("PATCH answered %d %s; want 200, strict", code, body)
	}

	code, body = send(t, a, g, http.MethodDelete, "/api/v1/browser/contexts/{id}/egress", own+"/egress", "")
	if code != http.StatusOK {
		t.Fatalf("DELETE .../egress answered %d %s; want 200", code, body)
	}

	if want := []string{wsID(30) + " true " + by, wsID(30) + " clear " + by}; strings.Join(c.strictAsked, "|") !=
		strings.Join(want, "|") {
		t.Errorf("the ledger was asked %q; want %q", c.strictAsked, want)
	}

	for name, tc := range map[string]struct {
		grant                         *webauth.Grant
		err                           error
		method, pattern, target, body string
		code                          int
		reply                         api.ErrorCode
	}{
		"a change naming nothing": {g, nil, http.MethodPatch, "/api/v1/browser/contexts/{id}", own, `{}`,
			http.StatusBadRequest, api.CodeBadRequest},
		"a member it does not know": {g, nil, http.MethodPatch, "/api/v1/browser/contexts/{id}", own,
			`{"strict_egress": true, "pin": "8.8.8.8"}`, http.StatusBadRequest, api.CodeBadRequest},
		"another application's, made strict": {g, nil, http.MethodPatch, "/api/v1/browser/contexts/{id}",
			"/api/v1/browser/contexts/" + wsID(31), `{"strict_egress": true}`, http.StatusNotFound, api.CodeNotFound},
		"another application's, cleared": {g, nil, http.MethodDelete, "/api/v1/browser/contexts/{id}/egress",
			"/api/v1/browser/contexts/" + wsID(31) + "/egress", "", http.StatusNotFound, api.CodeNotFound},
		"a key without the scope, made strict": {keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions), nil,
			http.MethodPatch, "/api/v1/browser/contexts/{id}", own, `{"strict_egress": true}`, http.StatusForbidden,
			api.CodeForbidden},
		"a key without the scope, cleared": {keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions), nil,
			http.MethodDelete, "/api/v1/browser/contexts/{id}/egress", own + "/egress", "", http.StatusForbidden,
			api.CodeForbidden},
		"nothing measured": {g, api.ErrStrictNotOffered, http.MethodPatch, "/api/v1/browser/contexts/{id}", own,
			`{"strict_egress": true}`, http.StatusNotImplemented, api.CodeNotOffered},
		"not created strict where nothing is measured": {g, api.ErrStrictNotOffered, http.MethodPost,
			"/api/v1/browser/contexts", "/api/v1/browser/contexts", `{"external_id": "u", "strict_egress": true}`,
			http.StatusNotImplemented, api.CodeNotOffered},
		"the ledger did not answer": {g, errors.New("the ledger did not answer"), http.MethodDelete,
			"/api/v1/browser/contexts/{id}/egress", own + "/egress", "", http.StatusServiceUnavailable,
			api.CodeUnavailable},
	} {
		c := twoApplicationsContexts()
		c.err = tc.err

		code, body := send(t, contextsAPI(t, c), tc.grant, tc.method, tc.pattern, tc.target, tc.body)
		if code != tc.code || codeOf(t, body) != tc.reply {
			t.Errorf("%s: answered %d %s; want %d %s", name, code, body, tc.code, tc.reply)
		}

		if tc.code != http.StatusOK && len(c.strictAsked) != 0 {
			t.Errorf("%s: a refused change was carried out: %q", name, c.strictAsked)
		}
	}
}

// A STRICT CONTEXT'S SESSION NO HOST AT ITS PIN COULD RUN IS 409 egress_unavailable (#1565), naming its
// pin and the one way to move it, so an operator who retired its host is never left stuck.
func TestAStrictSessionWithNoHostAtItsPinNamesItAndItsClearing(t *testing.T) {
	t.Parallel()

	b := twoApplications()
	b.err = &api.EgressUnavailable{ContextID: wsID(30), Pin: "8.8.8.8"}

	code, body := send(t, browsersAPI(t, b), keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions,
		webauth.ScopeBrowserContexts),
		http.MethodPost, "/api/v1/browser/sessions", "/api/v1/browser/sessions", `{"context_id": "c1"}`)
	if code != http.StatusConflict || codeOf(t, body) != api.CodeEgressUnavailable ||
		!strings.Contains(string(body), "8.8.8.8") ||
		!strings.Contains(string(body), "DELETE /api/v1/browser/contexts/"+wsID(30)+"/egress") {
		t.Errorf("answered %d %s; want 409 egress_unavailable naming the pin and its clearing", code, body)
	}
}
