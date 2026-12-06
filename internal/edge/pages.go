package edge

import (
	"bytes"
	"html/template"
	"net/http"

	"github.com/junioryono/billet/internal/api"
)

// The few pages the authorisation server shows a person: what a client asks, a
// device code to enter and confirm, and why something was refused. Plain HTML,
// no script and no style from anywhere, so the policy below allows nothing but
// posting their own forms.

// pageData is one page's content; its name picks the template.
type pageData interface{ name() string }

type field struct{ Name, Value string }

type consentPage struct {
	Person, Client, Origin, Resource, Scope string
	CLI                                     bool
	Fields                                  []field
}

func (consentPage) name() string { return "consent" }

type deviceEntryPage struct{ Person, UserCode, FormToken string }

func (deviceEntryPage) name() string { return "device-entry" }

type deviceConfirmPage struct{ Person, UserCode, Address, AskedAt, Resource, FormToken string }

func (deviceConfirmPage) name() string { return "device-confirm" }

type errorPage struct{ Title, Words string }

func (errorPage) name() string { return "error" }

type donePage struct{ Title, Words string }

func (donePage) name() string { return "done" }

// homePage is the edge's origin to a signed-in browser (#1580).
type homePage struct {
	Name, Login, Issuer, Linked, Ends string
	GitHub, CanLink                   bool
	Owners, Repositories              []string
	FormToken, FormField              string
}

func (homePage) name() string { return "home" }

// choosePage offers a signed-out browser each way it may sign in.
type choosePage struct{ Ways []signInWay }

func (choosePage) name() string { return "choose" }

// signedOutPage is what a browser is shown once its sign-out form ended its session.
type signedOutPage struct{ Ways []signInWay }

func (signedOutPage) name() string { return "signed-out" }

var pages = template.Must(template.New("pages").Parse(`
{{define "head"}}<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>{{.}} · billet</title></head><body>{{end}}
{{define "foot"}}</body></html>{{end}}

{{define "consent"}}{{template "head" "Approve a client"}}
<h1>Approve a client?</h1>
<p>You are signed in as <strong>{{.Person}}</strong>.</p>
{{if .CLI}}<p><strong>billet's command line</strong> asks to act on your workspaces on this control plane.</p>
{{else}}<p>A client that calls itself <strong>{{.Client}}</strong> asks to act on your workspaces on this control plane. That name is the client's own claim; what this control plane knows is where the approval goes:</p>
<p><code>{{.Origin}}</code></p>{{end}}
<p>It may list, create, fork, suspend, resume and remove <em>your</em> workspaces ({{.Scope}}), through <code>{{.Resource}}</code>, until you or an operator revoke it. Approve only a client you just started yourself.</p>
<form method="post" action="/oauth/authorize">
{{range .Fields}}<input type="hidden" name="{{.Name}}" value="{{.Value}}">
{{end}}<button type="submit" name="decision" value="approve">Approve</button>
<button type="submit" name="decision" value="deny">Deny</button>
</form>
{{template "foot"}}{{end}}

{{define "device-entry"}}{{template "head" "Sign in a command"}}
<h1>Sign in billet's command line</h1>
<p>You are signed in as <strong>{{.Person}}</strong>. Enter the code the command printed.</p>
<form method="post" action="/oauth/device">
<input type="hidden" name="step" value="lookup">
<input type="hidden" name="form_token" value="{{.FormToken}}">
<input type="text" name="user_code" value="{{.UserCode}}" autocomplete="off" autocapitalize="characters" spellcheck="false" maxlength="9" required>
<button type="submit">Continue</button>
</form>
{{template "foot"}}{{end}}

{{define "device-confirm"}}{{template "head" "Confirm a sign-in"}}
<h1>Approve this sign-in?</h1>
<p>You are signed in as <strong>{{.Person}}</strong>.</p>
<p><strong>billet's command line</strong> asked to act on your workspaces, through <code>{{.Resource}}</code>:</p>
<ul><li>code <strong>{{.UserCode}}</strong></li><li>from address <code>{{.Address}}</code>, as this control plane saw it (a proxy's, if one is in front of it)</li><li>at {{.AskedAt}}</li></ul>
<p><strong>Approve only a code you started yourself, just now.</strong> Somebody who sends you a code is asking for your workspaces.</p>
<form method="post" action="/oauth/device">
<input type="hidden" name="user_code" value="{{.UserCode}}">
<input type="hidden" name="form_token" value="{{.FormToken}}">
<button type="submit" name="decision" value="approve">Approve</button>
<button type="submit" name="decision" value="deny">Deny</button>
</form>
{{template "foot"}}{{end}}

{{define "error"}}{{template "head" .Title}}<h1>{{.Title}}</h1><p>{{.Words}}.</p>{{template "foot"}}{{end}}

{{define "done"}}{{template "head" .Title}}<h1>{{.Title}}</h1><p>{{.Words}}</p>{{template "foot"}}{{end}}

{{define "home"}}{{template "head" "Signed in"}}
<h1>billet</h1>
<p>You are signed in to this control plane as <strong>{{.Name}}</strong>{{if .GitHub}} (GitHub <strong>{{.Login}}</strong>){{else}} by <strong>{{.Issuer}}</strong>{{if .Linked}}, linked to GitHub <strong>{{.Linked}}</strong>{{end}}{{end}}.</p>
<h2>What you see</h2>
{{if or .Owners .Repositories}}<ul>
{{range .Owners}}<li>every repository of <strong>{{.}}</strong> this deployment serves</li>
{{end}}{{range .Repositories}}<li><strong>{{.}}</strong></li>
{{end}}</ul>{{else}}<p>No repository this deployment serves.</p>{{end}}
<p>This session ends <strong>{{.Ends}}</strong>.</p>
<h2>For programs</h2>
<ul><li><a href="/api/v1/openapi.json">The API's document</a> (OpenAPI)</li><li><a href="/api/v1/session">Who this session is, as the API says it</a></li></ul>
{{if .CanLink}}<p><a href="/auth/link/github">Link a GitHub account</a></p>{{end}}
{{if .FormToken}}<form method="post" action="/auth/sign-out">
<input type="hidden" name="{{.FormField}}" value="{{.FormToken}}">
<button type="submit">Sign out</button>
</form>{{else}}<p>This page offers no sign-out: the browser sent no sign-out token for this session. Clear this site's cookies to sign out here.</p>{{end}}
{{template "foot"}}{{end}}

{{define "choose"}}{{template "head" "Sign in"}}
<h1>Sign in to billet</h1>
<ul>{{range .Ways}}<li><a href="{{.Start}}">Sign in with {{.Name}}</a></li>
{{end}}</ul>
{{template "foot"}}{{end}}

{{define "signed-out"}}{{template "head" "Signed out"}}
<h1>Signed out</h1>
<p>This browser's session with this control plane has ended.</p>
{{if .Ways}}<ul>{{range .Ways}}<li><a href="{{.Start}}">Sign in with {{.Name}}</a></li>
{{end}}</ul>{{end}}
{{template "foot"}}{{end}}
`))

// page writes one page. formTo is an origin besides this one its form may post
// on to, as a consent page's approval is a redirect to the client: a browser
// holds a form's redirect to form-action too.
func (s *Server) page(w http.ResponseWriter, status int, formTo string, data pageData) {
	var buf bytes.Buffer
	if err := pages.ExecuteTemplate(&buf, data.name(), data); err != nil {
		api.WriteError(w, http.StatusInternalServerError, api.CodeUnavailable, "the page could not be written")

		return
	}

	action := "'self'"
	if formTo != "" {
		action += " " + formTo
	}

	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; form-action "+action+
		"; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)

	// html/template ESCAPED EVERY VALUE in its context; a write that fails is a
	// connection that has gone, with nobody to tell.
	if _, err := w.Write(buf.Bytes()); err != nil {
		_ = err
	}
}
