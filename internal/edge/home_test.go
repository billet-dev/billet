package edge

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/webauth"
)

// navigate marks a request as a browser's top-level navigation, as its fetch metadata does.
func navigate(req *http.Request) {
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
}

// githubOnlyRig is a rig whose edge signs people in with the sign-in GitHub App alone.
func githubOnlyRig(t *testing.T) *rig {
	t.Helper()

	r := newRig(t, nil)

	srv, err := New(t.Context(), Options{Origin: origin, Secure: true, Lifetime: 12 * time.Hour,
		Recheck: 5 * time.Minute, Served: webauth.NewScope([]string{"acme"}, nil), Store: r.store, GitHub: r.gh,
		API: r.api, Schema: []byte(`{}`), Now: r.clock.Now, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	r.srv, r.h = srv, srv.Handler()

	return r
}

// A BROWSER AT THE EDGE'S ORIGIN, SIGNED OUT, IS SENT TO SIGN IN (#1580): to its one way where
// there is one, offered each where there are several; a program is answered 401 as the API
// answers it, never redirected, and nothing else is a page.
func TestTheOriginSendsASignedOutBrowserToSignIn(t *testing.T) {
	t.Parallel()

	one := githubOnlyRig(t)

	rec := one.do(http.MethodGet, "/", navigate)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/auth/github/start" {
		t.Errorf("one way to sign in: %d to %q, want 303 to its start", rec.Code, rec.Header().Get("Location"))
	}

	// A BROWSER THAT SENDS NO FETCH METADATA, asking for a page, is sent too.
	rec = one.do(http.MethodGet, "/", func(req *http.Request) { req.Header.Set("Accept", "text/html") })
	if rec.Code != http.StatusSeeOther {
		t.Errorf("a navigation without fetch metadata: %d, want 303", rec.Code)
	}

	several := newRig(t, nil)

	rec = several.do(http.MethodGet, "/", navigate)
	body := rec.Body.String()

	if rec.Code != http.StatusOK || !strings.Contains(body, `href="/auth/github/start"`) ||
		!strings.Contains(body, `href="/auth/oidc/corp/start"`) {
		t.Errorf("several ways to sign in: %d %s, want a page offering each", rec.Code, body)
	}

	for name, edit := range map[string]func(*http.Request){
		"a program":            func(req *http.Request) { req.Header.Set("Accept", "application/json") },
		"a script's fetch":     func(req *http.Request) { req.Header.Set("Sec-Fetch-Mode", "cors") },
		"a frame's navigation": func(req *http.Request) { navigate(req); req.Header.Set("Sec-Fetch-Dest", "iframe") },
	} {
		rec := one.do(http.MethodGet, "/", edit)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Header().Get("Content-Type"), "json") {
			t.Errorf("%s: %d %s, want the API's 401", name, rec.Code, rec.Header().Get("Content-Type"))
		}
	}

	rec = one.do(http.MethodGet, "/", func(req *http.Request) {
		navigate(req)
		req.Header.Set("Authorization", "Bearer something")
	})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("a bearer token at the page: %d, want 400", rec.Code)
	}

	// THE API AND ANY OTHER PATH ARE NEVER SENT TO SIGN IN.
	for target, want := range map[string]int{"/api/v1/session": http.StatusUnauthorized, "/nowhere": http.StatusNotFound,
		"/index.html": http.StatusNotFound} {
		if rec := one.do(http.MethodGet, target, navigate); rec.Code != want {
			t.Errorf("a navigation to %s: %d, want %d", target, rec.Code, want)
		}
	}
}

// A SIGN-IN WITH NO RETURN LANDS ON THE ORIGIN (#1580), which now shows who signed in.
func TestASignInWithNoReturnLandsOnTheOrigin(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)

	start := r.do(http.MethodGet, "/auth/github/start", nil)
	state := mustQuery(t, start.Header().Get("Location")).Get("state")
	signin := cookiesOf(start)["__Host-billet-signin"]

	cb := r.do(http.MethodGet, "/auth/github/callback?code=the-code&state="+url.QueryEscape(state),
		func(req *http.Request) { req.AddCookie(signin) })
	if cb.Code != http.StatusSeeOther || cb.Header().Get("Location") != origin+"/" {
		t.Fatalf("callback: %d to %q, want the origin", cb.Code, cb.Header().Get("Location"))
	}

	session := cookiesOf(cb)["__Host-billet-session"]
	if session == nil {
		t.Fatal("no session")
	}

	page := r.do(http.MethodGet, "/", func(req *http.Request) { navigate(req); req.AddCookie(session) })
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "You are signed in") {
		t.Errorf("the origin after a sign-in: %d %s", page.Code, page.Body)
	}
}

var signOutTokenIn = regexp.MustCompile(`name="form_token" value="([^"]+)"`)

// A SIGNED-IN BROWSER AT THE ORIGIN IS SHOWN WHO IT IS (#1580): a page of billet's own, kept by
// no cache, under a policy that loads nothing and posts only to itself, naming the person, what
// they see and when the session ends, with a sign-out button.
func TestTheOriginShowsASignedInBrowserWhoItIs(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()

	rec := r.do(http.MethodGet, "/", func(req *http.Request) { navigate(req); b.send(req) })
	body := rec.Body.String()

	if rec.Code != http.StatusOK {
		t.Fatalf("the page: %d %s", rec.Code, body)
	}

	h := rec.Header()
	for name, want := range map[string]string{
		"Content-Type":            "text/html; charset=utf-8",
		"Cache-Control":           "no-store",
		"Content-Security-Policy": "default-src 'none'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'",
		"X-Frame-Options":         "DENY",
		"Referrer-Policy":         "same-origin",
	} {
		if got := h.Get(name); got != want {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}

	row := r.store.only()

	for _, want := range []string{
		"You are signed in", "<strong>" + row.Subject + "</strong>", "<strong>acme/api</strong>",
		row.ExpiresAt.UTC().Format(time.RFC1123), `action="/auth/sign-out"`, `href="/api/v1/openapi.json"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q:\n%s", want, body)
		}
	}

	if strings.Contains(body, "globex/x") {
		t.Errorf("the page names a repository this deployment does not serve:\n%s", body)
	}

	if strings.Contains(body, "<script") || strings.Contains(body, "<link") || strings.Contains(body, "<img") {
		t.Errorf("the page loads something:\n%s", body)
	}
}

// THE PAGE'S SIGN-OUT BUTTON SIGNS ITS SESSION OUT, AND ONLY FROM THIS ORIGIN (#1580): its form
// token is good for its own session alone, and the browser is shown that it signed out rather
// than sent back to sign in again.
func TestThePagesSignOutButtonEndsItsSessionAndNoOther(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()

	other := newRig(t, nil)
	ob := other.signIn()

	tokenOf := func(r *rig, b signedIn) string {
		t.Helper()

		page := r.do(http.MethodGet, "/", func(req *http.Request) { navigate(req); b.send(req) })

		m := signOutTokenIn.FindStringSubmatch(page.Body.String())
		if m == nil {
			t.Fatalf("no sign-out form token on the page: %s", page.Body)
		}

		return m[1]
	}

	token := tokenOf(r, b)
	foreign := tokenOf(other, ob)

	for name, edit := range map[string]struct {
		token string
		edit  func(*http.Request)
	}{
		"no origin":         {token, func(req *http.Request) { b.send(req) }},
		"another origin":    {token, func(req *http.Request) { b.send(req); req.Header.Set("Origin", "https://evil.example") }},
		"no token":          {"", func(req *http.Request) { b.send(req); req.Header.Set("Origin", origin) }},
		"another session's": {foreign, func(req *http.Request) { b.send(req); req.Header.Set("Origin", origin) }},
	} {
		form := url.Values{}
		if edit.token != "" {
			form.Set(signOutFormField, edit.token)
		}

		if rec := r.doForm("/auth/sign-out", form, edit.edit); rec.Code != http.StatusForbidden ||
			!r.store.only().EndedAt.IsZero() {
			t.Errorf("%s: %d, ended %v", name, rec.Code, r.store.only().EndedAt)
		}
	}

	rec := r.doForm("/auth/sign-out", url.Values{signOutFormField: {token}}, func(req *http.Request) {
		b.send(req)
		req.Header.Set("Origin", origin)
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Signed out") ||
		r.store.only().EndedAt.IsZero() {
		t.Fatalf("signing out by the page's form: %d %s", rec.Code, rec.Body)
	}

	if c := cookiesOf(rec)["__Host-billet-session"]; c == nil || c.MaxAge >= 0 {
		t.Errorf("the session cookie is not cleared: %+v", c)
	}

	if !other.store.only().EndedAt.IsZero() {
		t.Error("another session ended")
	}

	// THE ENDED SESSION'S BROWSER AT THE ORIGIN IS SIGNED OUT, its cookies cleared.
	page := r.do(http.MethodGet, "/", func(req *http.Request) { navigate(req); b.send(req) })
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "Sign in") ||
		cookiesOf(page)["__Host-billet-session"] == nil {
		t.Errorf("the origin to an ended session: %d %s", page.Code, page.Body)
	}
}

// COULD-NOT-TELL IS SAID, NEVER SENT ROUND A SIGN-IN (#1580): a session the ledger cannot read
// is answered 503 on a page, its cookies kept.
func TestTheOriginSaysWhenASessionCannotBeRead(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()

	r.store.mu.Lock()
	r.store.readErr = errors.New("the ledger did not answer")
	r.store.mu.Unlock()

	rec := r.do(http.MethodGet, "/", func(req *http.Request) { navigate(req); b.send(req) })
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Location") != "" ||
		cookiesOf(rec)["__Host-billet-session"] != nil {
		t.Errorf("a session that cannot be read: %d to %q, cookies %v", rec.Code, rec.Header().Get("Location"),
			cookiesOf(rec))
	}
}
