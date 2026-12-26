package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/webauth"
)

// AN APPLICATION'S BROWSER SESSIONS (#1022): a session started for an application's
// run, from a fresh profile, reached over CDP through the edge, and destroyed when it
// is released. Every route is an application's, scoped by the key's application alone:
// another application's session is one that does not exist.

// Browsers is where the API starts, reads and releases an application's browser
// sessions: the control plane's browser session controller, in a deployment.
type Browsers interface {
	// Start records a session for the controller to start. Its refusals are
	// ErrBrowsersNotOffered, ErrBrowserRefused (the request is not one billet offers),
	// ErrNoBrowserRoom (no host with room now), ErrNoBrowserGolden, ErrNoApplication, and an
	// *application.Exceeded; any other error is could-not-tell.
	Start(ctx context.Context, req BrowserStart) (BrowserSessionView, error)
	// Session reads one session: ErrNoBrowserSession for none.
	Session(ctx context.Context, id string) (BrowserSessionView, error)
	// Sessions is an application's newest sessions, at most limit, the ended ones only
	// when asked for.
	Sessions(ctx context.Context, applicationID string, includeEnded bool, limit int) ([]BrowserSessionView, error)
	// Release records that a session's release was asked by by; it ends nothing itself.
	Release(ctx context.Context, id, by string) error
	// MintLiveView mints a token that opens a session's live view: ErrNoBrowserSession
	// for a session not the application's, ErrBrowserSessionEnding, ErrTooManyLiveViews,
	// ErrNoApplication for a key that no longer stands; any other error is
	// could-not-tell.
	MintLiveView(ctx context.Context, req LiveViewMint) (LiveViewMinted, error)
	// RevokeLiveView revokes the application's token id, by its key keyID, which must
	// still stand, and answers it: ErrNoLiveView for one not the application's, and
	// ErrNoApplication for a key that no longer stands.
	RevokeLiveView(ctx context.Context, applicationID, keyID, id, by string) (browser.LiveView, error)
}

// BrowserStart is a session's start as the API asks it.
type BrowserStart struct {
	ApplicationID, KeyID string
	Interactive          bool
	// ContextID starts from, and Persist keeps, a context (#1023).
	ContextID string
	Persist   bool
	// Identity is the identity the session's browser chooses, as one JSON object; nil
	// is the controller's default.
	Identity              []byte
	IdleTimeout, Lifetime time.Duration
	// AllowedHosts is the list the session asks to be held to (#1031), nil for none.
	AllowedHosts []string
}

// BrowserSessionView is a session and its identity, split into what was chosen and
// what its guest reported of its own fields.
type BrowserSessionView struct {
	Session browser.Session
	// Identity is the identity the browser runs with, its chosen fields; GuestReport is
	// the guest's own fields as its engine read them from its page: the guest's word,
	// never billet's.
	Identity, GuestReport map[string]any
	// RecordsHosts says the session records the hostnames its requests name for its
	// application's operator (#1587), decided when it was made.
	RecordsHosts bool
	// EgressAddress is the address the session's traffic leaves from, as the edge measured it
	// when the session started (#1565), and EgressMeasuredAt when: zero while unknown. Read for
	// a session's own read alone.
	EgressAddress    netip.Addr
	EgressMeasuredAt time.Time
}

// The refusals a Browsers answers with.
var (
	ErrBrowsersNotOffered = errors.New("api: this control plane runs no browser sessions")
	ErrBrowserRefused     = errors.New("api: the browser session request is refused")
	ErrNoBrowserRoom      = errors.New("api: no browser session can be started now")
	// ErrNoBrowserGolden is a session no published browser golden offered here could start, or whose
	// context's is published and not offered: an operator's to mend, so no time to ask again is said.
	ErrNoBrowserGolden  = errors.New("api: no browser golden can start this session now")
	ErrNoBrowserSession = errors.New("api: no such browser session")
	// ErrAllowedHostsNotEnforced is a session that would run under a list of allowed hosts, which
	// no host that runs browser sessions enforces (#1031): not offered, and no use asking again
	// until one is upgraded.
	ErrAllowedHostsNotEnforced = errors.New("api: no host enforces a list of allowed hosts")

	// ErrBrowserHostStarting is a session with a list of allowed hosts while the host that will run
	// and enforce it is starting (#2279): a wait, answered 503.
	ErrBrowserHostStarting = errors.New("api: the host that runs browser sessions is starting")
	// ErrBrowsersSealed is a session while the deployment admits no new work (#2317): being drained, or
	// stopped or started again, or its admission could not be read. A wait, answered 503: nothing was recorded.
	ErrBrowsersSealed = errors.New("api: this deployment is not accepting new browser sessions now")
	// ErrBrowserGoldenStale is a session every browser golden of which no host can restore any more
	// (#1678): built under a host build none has now, which a rebuild, not a retry, changes.
	ErrBrowserGoldenStale = errors.New("api: every browser golden is one no host can restore any more")
	// ErrAllowedHostsConflict is a session whose application's and context's lists name no
	// host in common (#1031): their state, which no change to the request mends.
	ErrAllowedHostsConflict = errors.New("api: the application's and the context's allowed hosts name no host " +
		"in common")
	// ErrAllowedHostsUnreadable is a session or a context that would be held to a list of
	// allowed hosts the ledger holds and billet did not write (#1031): what it would admit
	// cannot be told, and no retry mends it.
	ErrAllowedHostsUnreadable = errors.New("api: a list of allowed hosts is not one billet wrote")
)

// CodeAllowedHostsUnreadable is a refusal for ErrAllowedHostsUnreadable, answered 503;
// CodeAllowedHostsConflict a session refused for ErrAllowedHostsConflict, answered 409; and
// CodeContextNotReady a session asked of a context whose save is in flight (#1023), answered 409
// with a Retry-After.
const (
	CodeAllowedHostsUnreadable = apiwire.CodeAllowedHostsUnreadable
	CodeAllowedHostsConflict   = apiwire.CodeAllowedHostsConflict
	CodeContextNotReady        = apiwire.CodeContextNotReady
	// CodeEgressUnavailable is a strict context's session no host at its pin could run (#1565).
	CodeEgressUnavailable = apiwire.CodeEgressUnavailable
)

// browserSessionsListed bounds a list of one application's sessions.
const browserSessionsListed = 200

// StartBrowserSessionRequest asks for a session.
type StartBrowserSessionRequest struct {
	// ContextID starts the session from a context's READY version, with its identity, and
	// Persist saves the session's profile to it at its release (#1023): one persisting
	// session a context at a time, refused 409 context_locked while another holds it and 409
	// context_not_ready, with a Retry-After, while one's save is in flight. A session that
	// does not persist starts from the READY version beside a writer. Persist names a
	// context.
	ContextID string `json:"context_id,omitempty"`
	Persist   bool   `json:"persist,omitempty"`
	// Interactive is a session a person will watch or drive through its live view.
	Interactive bool `json:"interactive,omitempty"`
	// IdleTimeoutSeconds and LifetimeSeconds bound the session; zero is the control
	// plane's default, and more than its maximum is refused.
	IdleTimeoutSeconds int64 `json:"idle_timeout_s,omitempty"`
	LifetimeSeconds    int64 `json:"lifetime_s,omitempty"`
	// Identity is the browser's chosen fields (locale, languages, timezone, screen,
	// window, scale, device, viewport, touch_points, mode, rendering); absent is the
	// control plane's default. The guest's own fields are read from the guest, never
	// given.
	Identity map[string]any `json:"identity,omitempty" nullable:"false"`
	// AllowedHosts is the only hosts the session may reach (#1031): exact DNS names, lower
	// case, with no wildcard, port or IP address, at most 64, within the application's list
	// and its context's when they have one. Absent asks for none of its own: the session is
	// held to the hosts its application's and its context's lists both name, and with
	// neither reaches every public destination, unless the control plane requires a list.
	AllowedHosts []string `json:"allowed_hosts,omitempty" nullable:"false"`
}

// BrowserSessionResponse is one session.
type BrowserSessionResponse struct {
	ID string `json:"id"`
	// State is starting, running, releasing, released or failed.
	State       browser.State `json:"state"`
	Interactive bool          `json:"interactive"`
	// CDPURL is the session's CDP endpoint, a WebSocket reached with one of the
	// application's keys as a bearer token, while it runs; for a session of a context, a key
	// that carries browser:contexts.
	CDPURL string `json:"cdp_url,omitempty"`
	// CreatedAt, StartedAt, EndedAt and ExpiresAt are RFC 3339; ExpiresAt is when the
	// session's release is asked whatever its activity.
	CreatedAt string `json:"created_at"`
	StartedAt string `json:"started_at,omitempty"`
	EndedAt   string `json:"ended_at,omitempty"`
	ExpiresAt string `json:"expires_at"`
	// IdleTimeoutSeconds is how long it may go without activity.
	IdleTimeoutSeconds int64 `json:"idle_timeout_s"`
	// ReleaseReason is why its release was asked: explicit, idle_timeout,
	// absolute_timeout, application_removed, failed_start, operator, context_deleted (its
	// context was deleted before its start restored it), context_unavailable (its context's
	// version is kept where this control plane cannot read it), site_not_offered (its start
	// was not yet recorded when its site left server.browsers.sites), keep_alive (a
	// keep-alive's session whose probe answered, or could not), egress_mismatch (a strict
	// context's session seen at its start from an address that is not its context's pin) or
	// egress_unmeasured (a strict context's session whose address could not be measured), or
	// passkeys_not_refused (an interactive session whose golden's Chrome does not refuse passkeys).
	ReleaseReason browser.ReleaseReason `json:"release_reason,omitempty"`
	// ContextID is the context it starts from, Persist whether it saves to it at its
	// release, and FromVersion the context's version it starts from, chosen when it was
	// recorded, empty for a fresh profile: its start restores it, and a start that cannot ends
	// the session.
	ContextID   string `json:"context_id,omitempty"`
	Persist     bool   `json:"persist,omitempty"`
	FromVersion string `json:"from_version,omitempty"`
	// SaveLost says the session was released without the save it was to make, which ends its
	// persisting: Persist is false from then on, and its context keeps the version it had. A
	// persisting session that never started ends its persisting too, with no save to lose.
	SaveLost bool `json:"save_lost,omitempty"`
	// Product is the browser's own report of itself, as Chrome/<build>.
	Product string `json:"product,omitempty"`
	// Identity is the identity the browser was given; GuestReport is what the guest
	// reported of its own fields (chrome, user_agent, cpus, device_memory,
	// webgl_renderer, fonts): the guest's word, as its engine read it.
	Identity    map[string]any `json:"identity,omitempty"`
	GuestReport map[string]any `json:"guest_report,omitempty"`
	// KeepAlive is a session the control plane started to keep its context signed in
	// (#1032): billet's own, with no CDP endpoint, no live view and no release but its own.
	KeepAlive bool `json:"keep_alive,omitempty"`
	// RestoreMillis and StartMillis are its start's measured times.
	RestoreMillis int64 `json:"restore_ms,omitempty"`
	StartMillis   int64 `json:"start_ms,omitempty"`
	// AllowedHosts is the one list of hosts the session may reach (#1031), decided when it
	// was made and never changed; absent, it reaches every public destination, unless
	// AllowedHostsUnreadable is set.
	AllowedHosts []string `json:"allowed_hosts,omitempty" nullable:"false"`
	// AllowedHostsUnreadable says the ledger holds a list of allowed hosts for the session that
	// billet did not write: what it may reach cannot be told, and it is never started.
	AllowedHostsUnreadable bool `json:"allowed_hosts_unreadable,omitempty"`
	// RecordsHosts says the session records the hostnames its requests name, and nothing else
	// of them, for its application's operator (#1587): decided when it was made, while its
	// operator's window was open, and never changed. Never a path, query, header or body.
	RecordsHosts bool `json:"records_hosts"`
	// EgressAddress is the public address the session's traffic leaves from, as billet measured
	// it when the session started (#1565): its node dialled the edge from the session's own
	// network, before its browser existed, and the edge recorded the address it came from. On a
	// session's own read alone, and absent while unknown (the deployment measures none, the
	// session's node is too old to, or the measurement did not arrive).
	EgressAddress string `json:"egress_address,omitempty"`
	// EgressMeasuredAt is when the edge measured EgressAddress, absent while it is unknown.
	EgressMeasuredAt string `json:"egress_measured_at,omitempty"`
}

// BrowserSessionList is an application's sessions, newest first.
type BrowserSessionList struct {
	Sessions []BrowserSessionResponse `json:"sessions"`
}

// browserRoutes are the routes of an application's browser sessions.
func browserRoutes() []Route {
	refusals := []int{http.StatusNotFound, http.StatusNotImplemented}

	return append([]Route{
		{Method: http.MethodPost, Pattern: "/api/v1/browser/sessions", OperationID: "startBrowserSession",
			Summary:  "Record a browser session for the application; the control plane starts it",
			Response: BrowserSessionResponse{}, Status: http.StatusCreated, Request: StartBrowserSessionRequest{},
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusTooManyRequests,
				http.StatusNotImplemented, http.StatusServiceUnavailable}, ApplicationKey: true,
			RetryAfter: []int{http.StatusConflict, http.StatusTooManyRequests, http.StatusServiceUnavailable}},
		{Method: http.MethodGet, Pattern: "/api/v1/browser/sessions", OperationID: "listBrowserSessions",
			Summary: "The application's browser sessions, newest first", Response: BrowserSessionList{},
			Parameters: []Parameter{{Name: "all", Description: "true includes released and failed sessions"}},
			Refusals:   []int{http.StatusBadRequest, http.StatusNotImplemented}, ApplicationKey: true},
		{Method: http.MethodGet, Pattern: "/api/v1/browser/sessions/{id}", OperationID: "getBrowserSession",
			Summary: "One of the application's browser sessions", Response: BrowserSessionResponse{},
			PathParameter: "id", Refusals: refusals, ApplicationKey: true},
		{Method: http.MethodPost, Pattern: "/api/v1/browser/sessions/{id}/release",
			OperationID: "releaseBrowserSession",
			Summary:     "Record a request to release one of the application's browser sessions; its browser is destroyed",
			Response:    BrowserSessionResponse{}, PathParameter: "id", Status: http.StatusAccepted,
			Refusals:       []int{http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented},
			ApplicationKey: true},
	}, liveViewRoutes()...)
}

var (
	refuseBrowsersNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane runs no browser sessions"}
	refuseBrowserNotFound = &Refusal{http.StatusNotFound, CodeNotFound, "no such browser session"}
	refuseBrowserUnread   = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the browser session could not be read just now; try again"}
	refuseNoBrowserRoom = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"no browser session can be started now: no host that runs them has room; try again"}
	refuseNoBrowserGolden = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"no browser golden this session could start from is published and offered now; an operator builds or offers one"}
	refuseAllowedHostsUnreadable = &Refusal{http.StatusServiceUnavailable, CodeAllowedHostsUnreadable,
		"a list of allowed hosts it would be held to is not one billet wrote, so what it admits cannot be told: an " +
			"application's is mended by its operator setting it again, a context's only by deleting the context; " +
			"asking again will not change that until then"}
	refuseBrowserGoldenStale = &Refusal{http.StatusConflict, CodeConflict,
		"every browser golden this session could start from was built under another Firecracker, host kernel, " +
			"guest kernel or CPU than every host that runs sessions has now; an operator rebuilds them with " +
			"`billet workspaces goldens build`"}
	refuseBrowserHostStarting = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the host that runs this deployment's browser sessions is starting, or away, and has not yet said it can " +
			"run one; try again"}
	refuseBrowsersSealed = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"this deployment is not accepting new browser sessions just now, or could not tell whether it is; nothing was " +
			"started; try again"}
	refuseAllowedHostsNotEnforced = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"a session with a list of allowed hosts is not offered: no host that could run its browser golden " +
			"enforces one; asking again will not change that until such a host is upgraded or can run it"}
)

// browserRetrySeconds is how long a start refused for want of a host or of room is told to wait. A host
// that stopped when idle takes a session about 40 s after its wake (measured 2026-12-19), of which the
// control plane answers for the last part alone, so a longer wait would be mostly waste.
const browserRetrySeconds = 5

// browserRoute is a browser session route: offered only where sessions run, to an
// application's key carrying browser:sessions.
func (a *API) browserRoute(h func(http.ResponseWriter, *http.Request, *webauth.Grant),
) func(http.ResponseWriter, *http.Request, *webauth.Grant) {
	return func(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
		// NOT OFFERED, TO EVERYONE ALIKE, where no session runs.
		if a.browsers == nil {
			a.writeRefusal(w, refuseBrowsersNotOffered)

			return
		}

		if refused := RequireApplication(g, webauth.ScopeBrowserSessions); refused != nil {
			a.writeRefusal(w, refused)

			return
		}

		h(w, r, g)
	}
}

// BrowserRefusal is a start refused for what it asked, in billet's own words: its
// Reason is the whole of what the API answers, and it is ErrBrowserRefused.
type BrowserRefusal struct{ Reason string }

func (r *BrowserRefusal) Error() string { return ErrBrowserRefused.Error() + ": " + r.Reason }

// Is makes a refusal ErrBrowserRefused.
func (r *BrowserRefusal) Is(target error) bool { return target == ErrBrowserRefused }

func (a *API) startBrowserSession(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	// AN OBJECT, as the document says: a null body would start a session of every default.
	body, err := io.ReadAll(r.Body)
	if err != nil || !startsAnObject(body) {
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest, "the body is one JSON object"})

		return
	}

	r.Body = io.NopCloser(bytes.NewReader(body))

	var req StartBrowserSessionRequest
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	// THE CONTROL PLANE'S OWN BOUNDS ARE ITS CONFIGURATION'S, judged by the controller;
	// here only what a duration can hold.
	if req.IdleTimeoutSeconds < 0 || req.LifetimeSeconds < 0 ||
		req.IdleTimeoutSeconds > maxBrowserSeconds || req.LifetimeSeconds > maxBrowserSeconds {
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"idle_timeout_s and lifetime_s are whole seconds, zero for the control plane's default"})

		return
	}

	// A SESSION OF A CONTEXT READS ITS SAVED STATE, and one that persists writes it: the key
	// carries browser:contexts as well.
	if req.ContextID != "" || req.Persist {
		if refused := RequireApplication(g, webauth.ScopeBrowserContexts); refused != nil {
			a.writeRefusal(w, refused)

			return
		}
	}

	start := BrowserStart{ApplicationID: g.Principal.ApplicationID, KeyID: g.Principal.KeyID,
		ContextID: req.ContextID, Persist: req.Persist, Interactive: req.Interactive,
		IdleTimeout:  time.Duration(req.IdleTimeoutSeconds) * time.Second,
		Lifetime:     time.Duration(req.LifetimeSeconds) * time.Second,
		AllowedHosts: req.AllowedHosts}

	if req.Identity != nil {
		raw, err := json.Marshal(req.Identity)
		if err != nil {
			a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest, "identity is one JSON object"})

			return
		}

		start.Identity = raw
	}

	v, err := a.browsers.Start(r.Context(), start)

	if notReady, ok := errors.AsType[*ContextNotReady](err); ok {
		writeContextNotReady(w, notReady)

		return
	}

	if exceeded, ok := errors.AsType[*application.Exceeded](err); ok {
		WriteQuotaRefusal(w, exceeded)

		return
	}

	switch {
	case errors.Is(err, ErrBrowserRefused):
		reason := "the browser session request is not one this control plane offers"
		if refusal, ok := errors.AsType[*BrowserRefusal](err); ok && refusal.Reason != "" {
			reason = refusal.Reason
		}

		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest, reason})

		return
	case errors.Is(err, ErrContextLocked), errors.Is(err, ErrNoContext), errors.Is(err, ErrContextsNotOffered):
		a.writeRefusal(w, contextRefusal(err))

		return
	case errors.Is(err, ErrAllowedHostsConflict):
		a.writeRefusal(w, &Refusal{http.StatusConflict, CodeAllowedHostsConflict,
			"the application's list of allowed hosts and its context's name no host in common, so the session has " +
				"none to run under; its operator changes the application's list, or the session names another context"})

		return
	case err != nil:
		refused := browserRefusal(err)

		// WHAT TIME ALONE MAY MEND SAYS WHEN TO ASK AGAIN: a host that is starting, a deployment that
		// admits nothing for now, or room. Another 503 is a read that failed, or a golden or a list
		// only a person mends.
		if refused == refuseBrowserHostStarting || refused == refuseBrowsersSealed || refused == refuseNoBrowserRoom {
			w.Header().Set("Retry-After", strconv.Itoa(browserRetrySeconds))
		}

		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusCreated, a.browserResponse(v))
}

// maxBrowserSeconds is the most seconds a duration holds.
const maxBrowserSeconds = int64(math.MaxInt64 / time.Second)

// startsAnObject is whether body's first JSON token opens an object.
func startsAnObject(body []byte) bool {
	tok, err := json.NewDecoder(bytes.NewReader(body)).Token()
	d, ok := tok.(json.Delim)

	return err == nil && ok && d == '{'
}

func (a *API) listBrowserSessions(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	all := r.URL.Query().Get("all")
	if all != "" && all != "true" && all != "false" {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "all is true or false")

		return
	}

	views, err := a.browsers.Sessions(r.Context(), g.Principal.ApplicationID, all == "true", browserSessionsListed)
	if err != nil {
		a.writeRefusal(w, browserRefusal(err))

		return
	}

	out := BrowserSessionList{Sessions: make([]BrowserSessionResponse, 0, len(views))}
	for i := range views {
		out.Sessions = append(out.Sessions, a.browserResponse(views[i]))
	}

	WriteJSON(w, http.StatusOK, out)
}

func (a *API) getBrowserSession(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	v, refused := a.ownBrowserSession(r.Context(), g, r.PathValue("id"))
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, a.browserResponse(v))
}

func (a *API) releaseBrowserSession(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	id := r.PathValue("id")

	current, refused := a.ownBrowserSession(r.Context(), g, id)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	// A KEEP-ALIVE'S SESSION IS BILLET'S (#1032), released when its probe has answered.
	if current.Session.KeepAliveRun != "" {
		a.writeRefusal(w, RefuseKeepAliveSession)

		return
	}

	// A PERSISTING SESSION'S RELEASE SAVES ITS PROFILE INTO ITS CONTEXT, when its key says:
	// a write of the context's sign-in, which a key without browser:contexts makes none of.
	// One that never started, or has ended, saves nothing, and any of its keys releases it.
	if s := current.Session; s.Persist && !s.StartedAt.IsZero() && !s.State.Terminal() {
		if refused := RequireApplication(g, webauth.ScopeBrowserContexts); refused != nil {
			a.writeRefusal(w, refused)

			return
		}
	}

	if err := a.browsers.Release(r.Context(), id,
		application.ActorKey(g.Principal.ApplicationID, g.Principal.KeyID)); err != nil {
		a.writeRefusal(w, browserRefusal(err))

		return
	}

	v, refused := a.ownBrowserSession(r.Context(), g, id)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusAccepted, a.browserResponse(v))
}

// ownBrowserSession is session id when it is g's application's: another application's
// is one that does not exist.
func (a *API) ownBrowserSession(ctx context.Context, g *webauth.Grant, id string) (BrowserSessionView, *Refusal) {
	v, err := a.browsers.Session(ctx, id)

	switch {
	case errors.Is(err, ErrNoBrowserSession):
		return BrowserSessionView{}, refuseBrowserNotFound
	case err != nil:
		return BrowserSessionView{}, refuseBrowserUnread
	case v.Session.ApplicationID != g.Principal.ApplicationID:
		return BrowserSessionView{}, refuseBrowserNotFound
	}

	return v, nil
}

// EgressUnavailable is a strict context's session refused at its creation (#1565): no host is known
// at the context's pin now.
type EgressUnavailable struct{ ContextID, Pin string }

func (e *EgressUnavailable) Error() string {
	return "api: no host is known at the strict context's pin"
}

// PasskeysNotRefused is an interactive session, or a live view of any, on a browser golden whose
// Chrome does not refuse passkeys (#2452), named with that Chrome, empty where it named no build. Rechecked says
// the golden has been asked again since, and only the session, which began before, is refused.
type PasskeysNotRefused struct {
	GoldenID, Product string
	Rechecked         bool
}

func (e *PasskeysNotRefused) Error() string {
	return "api: the browser golden's Chrome does not refuse passkeys"
}

// refusal is e in billet's words.
func (e *PasskeysNotRefused) refusal() *Refusal {
	chrome := "a Chrome"
	if e.Product != "" {
		chrome = e.Product + ", a Chrome"
	}

	if e.Rechecked {
		return &Refusal{http.StatusConflict, CodeConflict, "this session began while its browser golden " + e.GoldenID +
			" was found to run " + chrome + " that does not refuse passkeys, so no live view of it opens; the golden " +
			"is being asked again, or was, so start another session"}
	}

	return &Refusal{http.StatusConflict, CodeConflict, "browser golden " + e.GoldenID + " runs " + chrome +
		" that does not refuse passkeys, whose dialog would take a person's clicks and keys where no live view " +
		"shows it, so no new interactive session and no live view of a new session runs on it; to fix it, an operator " +
		"builds another browser golden from an image whose Chrome refuses them and retires this one, or has this one " +
		"asked again with billet workspaces goldens recheck-passkeys"}
}

// browserRefusal is a Browsers error in billet's words.
func browserRefusal(err error) *Refusal {
	if unavailable, ok := errors.AsType[*EgressUnavailable](err); ok {
		return &Refusal{http.StatusConflict, CodeEgressUnavailable, "the browser context is strict and pinned to " +
			unavailable.Pin + ", and no host is known at that address now; to let its next session leave from " +
			"another address, clear its pin with DELETE /api/v1/browser/contexts/" + unavailable.ContextID + "/egress"}
	}

	if notRefused, ok := errors.AsType[*PasskeysNotRefused](err); ok {
		return notRefused.refusal()
	}

	switch {
	case errors.Is(err, ErrBrowsersNotOffered):
		return refuseBrowsersNotOffered
	case errors.Is(err, ErrNoBrowserSession):
		return refuseBrowserNotFound
	case errors.Is(err, ErrNoBrowserGolden):
		return refuseNoBrowserGolden
	case errors.Is(err, ErrNoBrowserRoom):
		return refuseNoBrowserRoom
	case errors.Is(err, ErrAllowedHostsNotEnforced):
		return refuseAllowedHostsNotEnforced
	case errors.Is(err, ErrBrowserHostStarting):
		return refuseBrowserHostStarting
	case errors.Is(err, ErrBrowsersSealed):
		return refuseBrowsersSealed
	case errors.Is(err, ErrBrowserGoldenStale):
		return refuseBrowserGoldenStale
	case errors.Is(err, ErrAllowedHostsUnreadable):
		return refuseAllowedHostsUnreadable
	case errors.Is(err, ErrNoApplication):
		return refuseApplicationGone
	default:
		return refuseBrowserUnread
	}
}

// browserResponse is v as the API answers it.
func (a *API) browserResponse(v BrowserSessionView) BrowserSessionResponse {
	s := v.Session

	out := BrowserSessionResponse{ID: s.ID, State: s.State, Interactive: s.Interactive,
		CreatedAt: timeStamp(s.CreatedAt), StartedAt: timeStamp(s.StartedAt), EndedAt: timeStamp(s.EndedAt),
		ExpiresAt: timeStamp(s.Deadline), IdleTimeoutSeconds: int64(s.IdleTimeout / time.Second),
		ReleaseReason: s.Reason, Product: s.Product, Identity: v.Identity, GuestReport: v.GuestReport,
		ContextID: s.ContextID, Persist: s.Persist, FromVersion: s.FromVersion, SaveLost: s.SaveLost(),
		RestoreMillis: s.RestoreMillis, StartMillis: s.StartMillis, KeepAlive: s.KeepAliveRun != "",
		AllowedHosts: s.AllowedHosts, AllowedHostsUnreadable: s.AllowedHostsUnreadable, RecordsHosts: v.RecordsHosts}

	if v.EgressAddress.IsValid() {
		out.EgressAddress, out.EgressMeasuredAt = v.EgressAddress.String(), timeStamp(v.EgressMeasuredAt)
	}

	if s.State == browser.StateRunning && a.cdpOrigin != "" && s.KeepAliveRun == "" {
		out.CDPURL = a.cdpOrigin + "/api/v1/browser/sessions/" + s.ID + "/cdp"
	}

	return out
}

// timeStamp is t in RFC 3339, empty for the zero time.
func timeStamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}

	return t.UTC().Format(time.RFC3339)
}
