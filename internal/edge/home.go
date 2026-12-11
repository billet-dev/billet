package edge

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/webauth"
)

// signOutFormField is the form field a page's sign-out button posts the session's CSRF token
// in, which a form posts since it cannot set the CSRF header.
const signOutFormField = "form_token"

// appPage is the edge's origin and each of the app's client routes (#1580, #519). A browser
// signed in is given the app's page; one signed out is sent to sign in, or offered each way it
// may, and brought back to the path it asked for. A request that is no browser's navigation is
// answered as the API answers it, its refusal's JSON, code and challenge, since a program needs
// the status, never a redirect or a page.
func (s *Server) appPage(w http.ResponseWriter, r *http.Request) {
	if headOnly(w, r) {
		return
	}

	// BACK TO THE PATH ASKED FOR, a path on this origin alone (returnPath); the origin itself
	// needs none, since a sign-in with no return lands there.
	back := ""
	if r.URL.Path != "/" {
		back = returnPath(r.URL.RequestURI())
	}

	if !s.browserSession(w, r, func(why *refusal) { s.signedOut(w, r, why, back) }) {
		return
	}

	// THE PAGE IS A BROWSER'S NAVIGATION'S ALONE: a program, a script's fetch or a frame
	// holding a session is pointed at the API, as one with a bearer token is.
	if !isNavigation(r) {
		api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
			"this page is a browser's; a program reads who it is at GET /api/v1/session")

		return
	}

	s.servePage(w)
}

// browserSession says the request to one of the app's paths carries a browser session that
// stands, or false once it has answered the request itself: a bearer token refused there,
// since the app is a browser's; a browser with no session that stands given to signedOut, its
// cookies cleared where its session ended; and every other refusal said, never a redirect.
func (s *Server) browserSession(w http.ResponseWriter, r *http.Request, signedOut func(*refusal)) bool {
	if len(r.Header.Values("Authorization")) > 0 {
		api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
			"this page is a browser's; a program reads who it is at GET /api/v1/session")

		return false
	}

	token, ok := s.cookies.SessionToken(r)
	switch {
	case !ok && s.cookies.SessionPresented(r):
		// TWO SESSION COOKIES, OR ONE THAT IS NO SESSION: what a cookie planted beside the
		// real one looks like, which no sign-in would mend. THE COOKIES ARE KEPT, as a sign-out
		// keeps them: clearing them would not reach a planted one's own path.
		s.refuse(w, r, refuseNoSession, "Sign-in could not be read", "The browser sent more than one session "+
			"cookie for this control plane, or one that is not a session; clear this site's cookies and sign in again")

		return false
	case !ok:
		signedOut(refuseNoCredential)

		return false
	}

	_, _, _, refused := s.session(r, token) //nolint:dogsled // only the refusal decides whether the app is served; the grant, CSRF hash and assertion end are other routes'
	switch refused {
	case nil:
		return true
	case refuseNoSession, refuseSignInAgain:
		// THE SESSION ENDED, EXPIRED, OR WAS SIGNED IN WITH WHAT THIS PROCESS NO LONGER HOLDS:
		// signed out, its cookies with it, and a new sign-in mends it.
		http.SetCookie(w, s.cookies.ClearSession())
		http.SetCookie(w, s.cookies.ClearCSRF())
		signedOut(refused)

		return false
	default:
		// EVERY OTHER REFUSAL IS SAID, never a redirect: could-not-tell, a refusal a new sign-in
		// would meet again (no repository, too many), and a proxy's naming another person, so a
		// browser is not sent round a sign-in that cannot end here, nor a refusal added later
		// made a redirect by default.
		if refused.clear {
			http.SetCookie(w, s.cookies.ClearSession())
			http.SetCookie(w, s.cookies.ClearCSRF())
		}

		title := "Not signed in"
		if refused.status == http.StatusServiceUnavailable {
			title = "Could not check your session"
		}
		s.refuse(w, r, refused, title, refused.message)

		return false
	}
}

// withReturn is a sign-in's start that brings its person back to back, a path on this origin
// returnPath admitted, or the start alone for none.
func withReturn(start, back string) string {
	if back == "" || back == "/" {
		return start
	}

	return start + "?" + url.Values{"return": {back}}.Encode()
}

// refuse answers a refusal at the origin: a browser's navigation a page saying it, anything
// else the API's JSON, with its challenge.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request, refused *refusal, title, words string) {
	if !isNavigation(r) {
		s.challenge(w, authentication{refused: refused}, resourceAPI)
		api.WriteError(w, refused.status, refused.code, refused.message)

		return
	}

	s.page(w, refused.status, "", errorPage{Title: title, Words: words})
}

// signedOut answers a request with no session that stands: a browser's navigation is sent to
// its one way to sign in, or offered each, brought back to back afterwards; anything else is
// the API's refusal, why the request holds no session (none presented, ended, or to sign in
// again), with its challenge.
func (s *Server) signedOut(w http.ResponseWriter, r *http.Request, why *refusal, back string) {
	if !isNavigation(r) {
		s.refuseAsAPI(w, why)

		return
	}

	ways := s.signInWays()
	for i := range ways {
		ways[i].Start = withReturn(ways[i].Start, back)
	}

	switch len(ways) {
	case 0:
		s.page(w, http.StatusNotFound, "", errorPage{Title: "Nothing to sign in with",
			Words: "This control plane serves no sign-in: neither a sign-in GitHub App nor an issuer that signs " +
				"people in is configured for its edge"})
	case 1:
		// SENT TO ITS START, which brings the browser back to back: a sign-in with no return
		// lands on the origin.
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

// checkSignOut is the rest of the browser rule a sign-out passes, its caller having checked the
// exact public origin before anything else: the session's CSRF token, in its header (the app)
// or in the form the page at the origin gave its sign-out button. It answers whether the form
// was what passed.
func (s *Server) checkSignOut(r *http.Request, csrfHash string) (bool, error) {
	if len(r.Header.Values(webauth.CSRFHeader)) > 0 {
		return false, webauth.CheckMutation(r, s.opts.Origin, csrfHash)
	}

	if err := r.ParseForm(); err != nil {
		return false, webauth.ErrNoCSRF
	}

	got := r.PostForm[signOutFormField]
	switch {
	case len(got) == 0 || got[0] == "":
		return false, webauth.ErrNoCSRF
	case len(got) != 1 || !webauth.SameHash(webauth.HashOf(got[0]), csrfHash):
		return false, webauth.ErrWrongCSRF
	}

	return true, nil
}

// signedOutAnswer answers a sign-out of a browser holding no session that stands: a page's
// form (a page left open past its session's end) is shown that it is signed out, and the app's
// request answered 204, as it always was. Nothing here grants or ends anything.
func (s *Server) signedOutAnswer(w http.ResponseWriter, r *http.Request) {
	if fromForm(r) {
		s.page(w, http.StatusOK, "", signedOutPage{Ways: s.signInWays()})

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// fromForm says a sign-out came from the page's form: its field posted, and no CSRF header,
// which a form cannot set. Whatever else asks is answered as the app is.
func fromForm(r *http.Request) bool {
	if len(r.Header.Values(webauth.CSRFHeader)) > 0 {
		return false
	}

	err := r.ParseForm()

	return err == nil && len(r.PostForm[signOutFormField]) > 0
}
