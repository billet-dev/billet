package edge

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
		"an object's":          func(req *http.Request) { navigate(req); req.Header.Set("Sec-Fetch-Dest", "object") },
		"an embed's":           func(req *http.Request) { navigate(req); req.Header.Set("Sec-Fetch-Dest", "embed") },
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

	rec := r.do(http.MethodGet, "/", func(req *http.Request) {
		navigate(req)
		b.send(req)
		req.AddCookie(&http.Cookie{Name: "__Host-billet-csrf", Value: b.csrf})
	})
	body := rec.Body.String()

	if rec.Code != http.StatusOK {
		t.Fatalf("the page: %d %s", rec.Code, body)
	}

	h := rec.Header()
	for name, want := range map[string]string{
		"Content-Type":                 "text/html; charset=utf-8",
		"Cache-Control":                "no-store",
		"Content-Security-Policy":      "default-src 'none'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'",
		"X-Frame-Options":              "DENY",
		"Referrer-Policy":              "same-origin",
		"X-Content-Type-Options":       "nosniff",
		"Cross-Origin-Resource-Policy": "same-origin",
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

	// WITHOUT THE SESSION'S OWN CSRF COOKIE the page offers no button, never one that would fail:
	// none sent, or another session's.
	other := r.signIn()

	for name, csrf := range map[string]string{"none": "", "another session's": other.csrf} {
		bare := r.do(http.MethodGet, "/", func(req *http.Request) {
			navigate(req)
			b.send(req)
			if csrf != "" {
				req.AddCookie(&http.Cookie{Name: "__Host-billet-csrf", Value: csrf})
			}
		})
		if strings.Contains(bare.Body.String(), `action="/auth/sign-out"`) {
			t.Errorf("a page drawn with %s CSRF cookie offers a sign-out button:\n%s", name, bare.Body)
		}
	}

	if strings.Contains(body, "globex/x") {
		t.Errorf("the page names a repository this deployment does not serve:\n%s", body)
	}

	if strings.Contains(body, "<script") || strings.Contains(body, "<link") || strings.Contains(body, "<img") {
		t.Errorf("the page loads something:\n%s", body)
	}
}

// endedOf says the session browser b holds has ended, as r's store says.
func endedOf(t *testing.T, r *rig, b signedIn) bool {
	t.Helper()

	r.store.mu.Lock()
	defer r.store.mu.Unlock()

	row, ok := r.store.byHash[webauth.Secret(b.session).Hash()]
	if !ok {
		t.Fatal("no session for the browser")
	}

	return !row.EndedAt.IsZero()
}

// formTokenOf is the sign-out form token the page at the origin gives browser b.
func formTokenOf(t *testing.T, r *rig, b signedIn) string {
	t.Helper()

	// AS A BROWSER SENDS IT, with the session's CSRF cookie beside its session cookie.
	page := r.do(http.MethodGet, "/", func(req *http.Request) {
		navigate(req)
		b.send(req)
		req.AddCookie(&http.Cookie{Name: "__Host-billet-csrf", Value: b.csrf})
	})

	m := signOutTokenIn.FindStringSubmatch(page.Body.String())
	if m == nil {
		t.Fatalf("no sign-out form token on the page: %s", page.Body)
	}

	return m[1]
}

// THE PAGE'S SIGN-OUT BUTTON SIGNS ITS SESSION OUT, AND ONLY FROM THIS ORIGIN (#1580): its form
// carries its own session's CSRF token, good for that session alone, and the browser is shown
// that it signed out rather than sent back to sign in again.
func TestThePagesSignOutButtonEndsItsSessionAndNoOther(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()
	other := r.signIn()

	token := formTokenOf(t, r, b)
	otherToken := formTokenOf(t, r, other)

	r.store.mu.Lock()
	sessionID := r.store.byHash[webauth.Secret(b.session).Hash()].ID
	r.store.mu.Unlock()

	for name, edit := range map[string]struct {
		token string
		edit  func(*http.Request)
	}{
		"no origin":         {token, func(req *http.Request) { b.send(req) }},
		"another origin":    {token, func(req *http.Request) { b.send(req); req.Header.Set("Origin", "https://evil.example") }},
		"no token":          {"", func(req *http.Request) { b.send(req); req.Header.Set("Origin", origin) }},
		"an empty token":    {"\x00empty", func(req *http.Request) { b.send(req); req.Header.Set("Origin", origin) }},
		"another session's": {otherToken, func(req *http.Request) { b.send(req); req.Header.Set("Origin", origin) }},
		// A TOKEN OF ANOTHER PURPOSE: the link form's, for this very session.
		"the link form's": {r.srv.linkFormToken(sessionID), func(req *http.Request) {
			b.send(req)
			req.Header.Set("Origin", origin)
		}},
	} {
		form := url.Values{}
		switch edit.token {
		case "":
		case "\x00empty":
			form.Set(signOutFormField, "")
		default:
			form.Set(signOutFormField, edit.token)
		}

		rec := r.doForm("/auth/sign-out", form, edit.edit)
		if rec.Code != http.StatusForbidden || endedOf(t, r, b) || endedOf(t, r, other) {
			t.Errorf("%s: %d, ended %t and %t", name, rec.Code, endedOf(t, r, b), endedOf(t, r, other))
		}

		// A FORM REFUSED FOR ITS TOKEN IS ANSWERED A PAGE; one refused for its origin is the
		// edge's JSON, as it always was, before anything of the session was read.
		// A REQUEST WITHOUT THE FORM'S FIELD is no form, answered as the app is.
		if wantPage := name == "an empty token" || name == "another session's" || name == "the link form's"; wantPage !=
			strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
			t.Errorf("%s: answered %s", name, rec.Header().Get("Content-Type"))
		}
	}

	rec := r.doForm("/auth/sign-out", url.Values{signOutFormField: {token}}, func(req *http.Request) {
		b.send(req)
		req.Header.Set("Origin", origin)
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Signed out") || !endedOf(t, r, b) {
		t.Fatalf("signing out by the page's form: %d %s", rec.Code, rec.Body)
	}

	assertCleared(t, rec)

	if endedOf(t, r, other) {
		t.Error("another session ended")
	}

	// THE ENDED SESSION'S BROWSER AT THE ORIGIN IS SIGNED OUT, its cookies cleared.
	page := r.do(http.MethodGet, "/", func(req *http.Request) { navigate(req); b.send(req) })
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "Sign in") {
		t.Errorf("the origin to an ended session: %d %s", page.Code, page.Body)
	}
	assertCleared(t, page)

	// A PAGE LEFT OPEN PAST ITS SESSION'S END, its button pressed: shown it is signed out, with
	// its session's cookie or with none.
	for name, edit := range map[string]func(*http.Request){
		"its ended session's cookie": func(req *http.Request) { b.send(req); req.Header.Set("Origin", origin) },
		"no cookie":                  func(req *http.Request) { req.Header.Set("Origin", origin) },
	} {
		rec := r.doForm("/auth/sign-out", url.Values{signOutFormField: {token}}, edit)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Signed out") {
			t.Errorf("a stale page's sign-out with %s: %d %s", name, rec.Code, rec.Body)
		}
	}

	// NOTHING IS CHECKED OF A SESSION THAT NO LONGER STANDS, whatever token its form carries:
	// there is nothing left to end.
	for name, form := range map[string]url.Values{
		"another session's token": {signOutFormField: {otherToken}},
		"no token":                {signOutFormField: {""}},
	} {
		rec := r.doForm("/auth/sign-out", form, func(req *http.Request) { b.send(req); req.Header.Set("Origin", origin) })
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Signed out") {
			t.Errorf("a stale page's sign-out with %s: %d %s", name, rec.Code, rec.Body)
		}
	}

	// A COOKIE NAMING NO SESSION THE LEDGER EVER HELD, its page's button pressed.
	rec = r.doForm("/auth/sign-out", url.Values{signOutFormField: {token}}, func(req *http.Request) {
		req.AddCookie(&http.Cookie{Name: "__Host-billet-session", Value: "never-a-session"})
		req.Header.Set("Origin", origin)
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Signed out") {
		t.Errorf("a sign-out naming no session: %d %s", rec.Code, rec.Body)
	}

	// THE APP'S SIGN-OUT OF NOTHING is still 204.
	if rec := r.do(http.MethodPost, "/auth/sign-out", func(req *http.Request) { req.Header.Set("Origin", origin) }); rec.Code != http.StatusNoContent {
		t.Errorf("the app's sign-out with no session: %d, want 204", rec.Code)
	}
}

// A REFUSAL A NEW SIGN-IN WOULD NOT MEND IS SAID, NEVER A REDIRECT (#1580): a proxy that names
// another person than the session's, at the origin, is answered on a page; the session's own
// person, through the proxy, is shown who they are.
func TestTheOriginSaysARefusalASignInWouldNotMend(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")

	rec := r.do(http.MethodGet, "/", func(req *http.Request) { navigate(req); both(b, "tok-ursula")(req) })
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ursula@example.com") {
		t.Errorf("a proxy's session at the origin: %d %s", rec.Code, rec.Body)
	}

	rec = r.do(http.MethodGet, "/", func(req *http.Request) { navigate(req); both(b, "tok-victor")(req) })
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("Location") != "" ||
		!strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
		t.Errorf("a proxy naming another person: %d to %q (%s), want a page, never a redirect", rec.Code,
			rec.Header().Get("Location"), rec.Header().Get("Content-Type"))
	}
	assertCleared(t, rec)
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
		cookiesOf(rec)["__Host-billet-session"] != nil ||
		!strings.Contains(rec.Body.String(), "Could not check your session") {
		t.Errorf("a session that cannot be read: %d to %q, cookies %v: %s", rec.Code, rec.Header().Get("Location"),
			cookiesOf(rec), rec.Body)
	}

	// A PROGRAM is answered the API's refusal, never the page.
	rec = r.do(http.MethodGet, "/", func(req *http.Request) {
		req.Header.Set("Accept", "application/json")
		b.send(req)
	})
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Header().Get("Content-Type"), "json") {
		t.Errorf("a program whose session cannot be read: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
}

// A PAGE LEFT OPEN ACROSS A RESTART STILL SIGNS OUT (#1580): its button carries the session's own
// CSRF token, whose hash the ledger keeps, never one this process drew.
func TestAPageLeftOpenAcrossARestartStillSignsOut(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()
	token := formTokenOf(t, r, b)

	r.restart(t.Context(), r.clock.Now)

	rec := r.doForm("/auth/sign-out", url.Values{signOutFormField: {token}}, func(req *http.Request) {
		b.send(req)
		req.Header.Set("Origin", origin)
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Signed out") || !endedOf(t, r, b) {
		t.Errorf("a page's sign-out after a restart: %d %s, ended %t", rec.Code, rec.Body, endedOf(t, r, b))
	}
}

// A PROGRAM AT THE ORIGIN IS ANSWERED AS THE API ANSWERS IT (#1580): its refusal's JSON and its
// challenge where the edge mints tokens, and an ended session's own refusal, never the page.
func TestAProgramAtTheOriginIsAnsweredAsTheAPIAnswersIt(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)

	asProgram := func(req *http.Request) { req.Header.Set("Accept", "application/json") }

	rec := r.do(http.MethodGet, "/", asProgram)
	if rec.Code != http.StatusUnauthorized ||
		!strings.Contains(rec.Header().Get("WWW-Authenticate"), "/.well-known/oauth-protected-resource/api/v1") {
		t.Errorf("a program with no credential: %d, challenge %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}

	b := r.signIn()
	if rec := r.do(http.MethodPost, "/auth/sign-out", func(req *http.Request) {
		b.send(req)
		req.Header.Set("Origin", origin)
		req.Header.Set(webauth.CSRFHeader, b.csrf)
	}); rec.Code != http.StatusNoContent {
		t.Fatalf("signing out: %d", rec.Code)
	}

	rec = r.do(http.MethodGet, "/", func(req *http.Request) { asProgram(req); b.send(req) })
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "the session has ended") ||
		!strings.Contains(rec.Header().Get("Content-Type"), "json") {
		t.Errorf("a program with an ended session: %d %s %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
	}
}

// A SESSION GITHUB NOW GRANTS NOTHING SERVED IS SAID, NEVER SENT TO SIGN IN AGAIN (#1580): a new
// sign-in would meet the same refusal.
func TestTheOriginSaysASessionThatSeesNothing(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()

	r.gh.mu.Lock()
	r.gh.repos = []string{"globex/x"}
	r.gh.mu.Unlock()
	r.clock.advance(6 * time.Minute)

	rec := r.do(http.MethodGet, "/", func(req *http.Request) { navigate(req); b.send(req) })
	if rec.Code != http.StatusForbidden || rec.Header().Get("Location") != "" ||
		!strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
		t.Errorf("a session that sees nothing served: %d to %q (%s) %s", rec.Code, rec.Header().Get("Location"),
			rec.Header().Get("Content-Type"), rec.Body)
	}
	assertCleared(t, rec)
}

// assertCleared says rec cleared both of the browser's session cookies.
func assertCleared(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()

	for _, name := range []string{"__Host-billet-session", "__Host-billet-csrf"} {
		if c := cookiesOf(rec)[name]; c == nil || c.MaxAge >= 0 {
			t.Errorf("%s is not cleared: %+v", name, c)
		}
	}
}

// TWO SESSION COOKIES AT THE ORIGIN ARE SAID, AND KEPT (#1580): a browser is shown a page, a
// program the API's refusal; neither is sent to sign in, and nothing is cleared, as a sign-out
// clears nothing for them.
func TestTwoSessionCookiesAtTheOriginAreSaid(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()

	twice := func(req *http.Request) {
		b.send(req)
		req.AddCookie(&http.Cookie{Name: "__Host-billet-session", Value: "planted"})
	}

	page := r.do(http.MethodGet, "/", func(req *http.Request) { navigate(req); twice(req) })
	if page.Code != http.StatusUnauthorized || page.Header().Get("Location") != "" ||
		!strings.Contains(page.Header().Get("Content-Type"), "text/html") || len(page.Result().Cookies()) != 0 {
		t.Errorf("a browser with two session cookies: %d to %q (%s), cookies %v", page.Code,
			page.Header().Get("Location"), page.Header().Get("Content-Type"), page.Result().Cookies())
	}

	program := r.do(http.MethodGet, "/", func(req *http.Request) { req.Header.Set("Accept", "application/json"); twice(req) })
	if program.Code != http.StatusUnauthorized || !strings.Contains(program.Header().Get("Content-Type"), "json") {
		t.Errorf("a program with two session cookies: %d %s", program.Code, program.Header().Get("Content-Type"))
	}
}

// A SIGNED-IN REQUEST THAT IS NO NAVIGATION IS POINTED AT THE API (#1580): the page and the token
// in it are a browser's navigation's alone.
func TestASignedInProgramAtTheOriginIsPointedAtTheAPI(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()

	for name, edit := range map[string]func(*http.Request){
		"a program":        func(req *http.Request) { req.Header.Set("Accept", "application/json") },
		"a script's fetch": func(req *http.Request) { req.Header.Set("Sec-Fetch-Mode", "cors") },
		"a frame":          func(req *http.Request) { navigate(req); req.Header.Set("Sec-Fetch-Dest", "iframe") },
	} {
		rec := r.do(http.MethodGet, "/", func(req *http.Request) {
			edit(req)
			b.send(req)
			req.AddCookie(&http.Cookie{Name: "__Host-billet-csrf", Value: b.csrf})
		})
		if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), b.csrf) ||
			!strings.Contains(rec.Body.String(), "/api/v1/session") {
			t.Errorf("%s holding a session: %d %s", name, rec.Code, rec.Body)
		}
	}
}

// A SESSION THAT EXPIRED, NEVER ENDED, IS SIGNED OUT BY ITS PAGE WITHOUT A TOKEN CHECK (#1580):
// nothing is left to end.
func TestAnExpiredSessionsPageSignsOutWithoutATokenCheck(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	b := r.signIn()

	r.clock.advance(13 * time.Hour)

	rec := r.doForm("/auth/sign-out", url.Values{signOutFormField: {"not-its-token"}}, func(req *http.Request) {
		b.send(req)
		req.Header.Set("Origin", origin)
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Signed out") {
		t.Errorf("an expired session's page signing out: %d %s", rec.Code, rec.Body)
	}
	assertCleared(t, rec)
}
