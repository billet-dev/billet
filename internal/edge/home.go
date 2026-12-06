package edge

import (
	"net/http"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
)

// signOutFormField is the form field a page's sign-out button posts the session's CSRF token
// in, which a form posts since it cannot set the CSRF header.
const signOutFormField = "form_token"

// home is the edge's origin itself (#1580). A browser signed in is shown who it is, what it
// sees and when its session ends, with a sign-out button; one signed out is sent to sign in,
// or offered each way it may. A request that is no browser's navigation is answered as the
// API answers it, its refusal's JSON, code and challenge, since a program needs the status,
// never a redirect or a page.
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
		// real one looks like, which no sign-in would mend. THE COOKIES ARE KEPT, as a sign-out
		// keeps them: clearing them would not reach a planted one's own path.
		s.refuse(w, r, refuseNoSession, "Sign-in could not be read", "The browser sent more than one session "+
			"cookie for this control plane, or one that is not a session; clear this site's cookies and sign in again")

		return
	case !ok:
		s.signedOut(w, r, refuseNoCredential)

		return
	}

	g, csrfHash, until, refused := s.session(r, token)
	switch refused {
	case nil:
	case refuseNoSession, refuseSignInAgain:
		// THE SESSION ENDED, EXPIRED, OR WAS SIGNED IN WITH WHAT THIS PROCESS NO LONGER HOLDS:
		// signed out, its cookies with it, and a new sign-in mends it.
		http.SetCookie(w, s.cookies.ClearSession())
		http.SetCookie(w, s.cookies.ClearCSRF())
		s.signedOut(w, r, refused)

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

		title := "Not signed in"
		if refused.status == http.StatusServiceUnavailable {
			title = "Could not check your session"
		}
		s.refuse(w, r, refused, title, refused.message)

		return
	}

	// THE PAGE AND ITS TOKEN ARE A BROWSER'S NAVIGATION'S ALONE: a program, a script's fetch or a
	// frame holding a session is pointed at the API, as one with a bearer token is.
	if !isNavigation(r) {
		api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
			"this page is a browser's; a program reads who it is at GET /api/v1/session")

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
		FormField:    signOutFormField,
	}

	// THE SIGN-OUT BUTTON CARRIES THE SESSION'S OWN CSRF TOKEN, the cookie the browser sent
	// once it is the one the ledger keeps the hash of: a form cannot set the header, and a
	// token the ledger holds outlives this process, so a page left open across a restart
	// still signs out. Without it the page offers no button.
	if csrf, ok := s.cookies.CSRFToken(r); ok && webauth.SameHash(csrf.Hash(), csrfHash) {
		data.FormToken = csrf.Reveal()
	}

	if p.Kind == webauth.KindOIDC {
		if issuer, ok := s.issuerNamed(p.Issuer); ok && issuer.LinkGitHub && s.linksOn() {
			data.CanLink = true
		}
	}

	s.page(w, http.StatusOK, "", data)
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
// its one way to sign in, or offered each; anything else is the API's refusal, why the
// request holds no session (none presented, ended, or to sign in again), with its challenge.
func (s *Server) signedOut(w http.ResponseWriter, r *http.Request, why *refusal) {
	if !isNavigation(r) {
		s.challenge(w, authentication{refused: why}, resourceAPI)
		api.WriteError(w, why.status, why.code, why.message)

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

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}

	return ""
}
