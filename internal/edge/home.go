package edge

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
)

// signOutFormField is the form field a page's sign-out button posts its form token in.
const signOutFormField = "form_token"

// home is the edge's origin itself (#1580). A browser signed in is shown who it is, what it
// sees and when its session ends, with a sign-out button; one signed out is sent to sign in,
// or offered each way it may; a request that is no browser's navigation is answered as the
// API answers one with no credential, since a program needs the status, never a redirect.
func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	if headOnly(w, r) {
		return
	}

	if len(r.Header.Values("Authorization")) > 0 {
		api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
			"this page is a browser's; a program reads who it is at GET /api/v1/session")

		return
	}

	token, ok := s.cookies.SessionToken(r)
	switch {
	case !ok && s.cookies.SessionPresented(r):
		// TWO SESSION COOKIES, OR ONE THAT IS NO SESSION: what a cookie planted beside the
		// real one looks like, which no sign-in would mend.
		s.page(w, http.StatusBadRequest, "", errorPage{Title: "Sign-in could not be read",
			Words: "The browser sent more than one session cookie for this control plane, or one that is not a " +
				"session; clear this site's cookies and sign in again"})

		return
	case !ok:
		s.signedOut(w, r)

		return
	}

	g, _, until, refused := s.session(r, token)
	switch {
	case refused == nil:
	case refused == refuseNoSession || refused == refuseSignInAgain:
		// THE SESSION ENDED, EXPIRED, OR WAS SIGNED IN WITH WHAT THIS PROCESS NO LONGER HOLDS:
		// signed out, its cookies with it, and a new sign-in mends it.
		http.SetCookie(w, s.cookies.ClearSession())
		http.SetCookie(w, s.cookies.ClearCSRF())
		s.signedOut(w, r)

		return
	default:
		// EVERY OTHER REFUSAL IS SAID, never a redirect: could-not-tell, a refusal a new sign-in
		// would meet again (no repository, too many), and a proxy's naming another person, so a
		// browser is not sent round a sign-in that cannot end here, nor a refusal added later
		// made a redirect by default.
		if refused.clear {
			http.SetCookie(w, s.cookies.ClearSession())
			http.SetCookie(w, s.cookies.ClearCSRF())
		}
		s.page(w, refused.status, "", errorPage{Title: "Not signed in", Words: refused.message})

		return
	}

	p := g.Principal
	scope := g.Scope()

	ends := g.ExpiresAt
	if !until.IsZero() && until.Before(ends) {
		ends = until
	}

	data := homePage{
		Name:         firstOf(p.DisplayName, p.Subject),
		Login:        p.Subject,
		GitHub:       p.Kind == webauth.KindGitHub,
		Issuer:       p.Issuer,
		Linked:       p.LinkedLogin,
		Owners:       scope.Owners(),
		Repositories: scope.Repositories(),
		Ends:         ends.UTC().Format(time.RFC1123),
		FormToken:    s.signOutFormToken(p.SessionID),
		FormField:    signOutFormField,
	}
	if p.Kind == webauth.KindOIDC {
		if issuer, ok := s.issuerNamed(p.Issuer); ok && issuer.LinkGitHub && s.linksOn() {
			data.CanLink = true
		}
	}

	s.page(w, http.StatusOK, "", data)
}

// signedOut answers a request with no session: a browser's navigation is sent to its one way to
// sign in, or offered each; anything else is the API's 401.
func (s *Server) signedOut(w http.ResponseWriter, r *http.Request) {
	if !isNavigation(r) {
		// AS THE API ANSWERS A REQUEST WITH NO CREDENTIAL, its challenge included.
		s.challenge(w, authentication{refused: refuseNoCredential}, resourceAPI)
		refuseNoCredential.write(w, s.cookies)

		return
	}

	ways := s.signInWays()
	switch len(ways) {
	case 0:
		s.page(w, http.StatusNotFound, "", errorPage{Title: "Nothing to sign in with",
			Words: "This control plane serves no sign-in: neither a sign-in GitHub App nor an issuer that signs " +
				"people in is configured for its edge"})
	case 1:
		// SENT TO ITS START, which brings the browser back here: a sign-in with no return
		// lands on this page.
		http.Redirect(w, r, ways[0].Start, http.StatusSeeOther)
	default:
		s.page(w, http.StatusOK, "", choosePage{Ways: ways})
	}
}

// signInWay is one way a person may sign in here, and where it starts.
type signInWay struct{ Name, Start string }

// signInWays is every way this edge signs people in: the sign-in GitHub App, then each issuer
// that signs people in (one with a client, or one a proxy's assertion signs in), in the
// configuration's order.
func (s *Server) signInWays() []signInWay {
	var ways []signInWay

	if s.opts.GitHub != nil {
		ways = append(ways, signInWay{Name: "GitHub", Start: "/auth/github/start"})
	}

	for _, i := range s.opts.Issuers {
		if i.Assertion != nil || (i.Verifier != nil && i.Verifier.CanSignIn()) {
			ways = append(ways, signInWay{Name: i.Route, Start: "/auth/oidc/" + i.Route + "/start"})
		}
	}

	return ways
}

// isNavigation says r is a browser's top-level navigation: what its fetch metadata says (a
// navigation to a document, never a frame's, an embed's or an object's), or, from a browser that
// sends none, a request that asks for a page.
func isNavigation(r *http.Request) bool {
	if mode := r.Header.Get("Sec-Fetch-Mode"); mode != "" {
		dest := r.Header.Get("Sec-Fetch-Dest")

		return mode == "navigate" && (dest == "" || dest == "document")
	}

	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

// signOutFormToken is the token a session's page gives its sign-out form, which a form posts
// since it cannot set the CSRF header: an HMAC of the session under this process's key, so it
// is good for that session alone and for nothing but signing it out.
func (s *Server) signOutFormToken(session string) string {
	mac := hmac.New(sha256.New, s.sealKey)
	mac.Write([]byte("billet sign-out form\x00" + session))

	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// checkSignOut is the rest of the browser rule a sign-out passes, its caller having checked the
// exact public origin before anything else: either the session's CSRF token in its header (the
// app) or the form token this process gave the session's page (a form). It answers whether the
// form token was what passed.
func (s *Server) checkSignOut(r *http.Request, session, csrfHash string) (bool, error) {
	if len(r.Header.Values(webauth.CSRFHeader)) > 0 {
		return false, webauth.CheckMutation(r, s.opts.Origin, csrfHash)
	}

	if err := r.ParseForm(); err != nil {
		return false, webauth.ErrNoCSRF
	}

	got := r.PostForm[signOutFormField]
	switch {
	case len(got) == 0:
		return false, webauth.ErrNoCSRF
	case len(got) != 1 || !hmac.Equal([]byte(got[0]), []byte(s.signOutFormToken(session))):
		return false, webauth.ErrWrongCSRF
	}

	return true, nil
}

// signedOutAnswer answers a sign-out of a browser holding no session that stands: a page's
// form (a page left open past its session's end) is shown that it is signed out, and the app's
// request answered 204, as it always was. Nothing here grants or ends anything.
func (s *Server) signedOutAnswer(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err == nil && len(r.PostForm[signOutFormField]) > 0 {
		s.page(w, http.StatusOK, "", signedOutPage{Ways: s.signInWays()})

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}

	return ""
}
