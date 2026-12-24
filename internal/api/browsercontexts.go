package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/webauth"
)

// AN APPLICATION'S BROWSER CONTEXTS (#1023): saved browser state, an application's own,
// keyed by an external id it chooses, from which its sessions start and to which a
// persisting session saves. Every route is an application's, scoped by the key's
// application alone: another application's context is one that does not exist. A
// context's contents are never answered; what is answered is its status, its identity and
// when its READY version was saved.

// Contexts is where the API creates, reads and deletes an application's browser
// contexts: the ledger, through the allocator, in a deployment that keeps them.
type Contexts interface {
	// Create records a context: a *ContextExists for an external id the application has,
	// a *BrowserRefusal for a request billet does not offer, ErrNoApplication, and an
	// *application.Exceeded for its contexts quota; any other error is could-not-tell.
	Create(ctx context.Context, req ContextCreate) (BrowserContextView, error)
	// Context reads one of an application's: ErrNoContext for none, and for another
	// application's, told before anything else of it is read.
	Context(ctx context.Context, applicationID, id string) (BrowserContextView, error)
	// ByExternalID reads an application's context by its external id: ErrNoContext for
	// none.
	ByExternalID(ctx context.Context, applicationID, externalID string) (BrowserContextView, error)
	// Delete deletes one of an application's, shredding its data key, and answers it as it
	// stood with its deletion's time: ErrNoContext for none and for another application's,
	// ErrContextLocked while a persisting session holds it.
	Delete(ctx context.Context, applicationID, id, by string) (BrowserContextView, error)
	// SetStrict makes one of an application's contexts strict, or not (#1565), audited, and
	// answers it as it now stands: ErrNoContext for none and for another application's,
	// ErrStrictNotOffered where no session's egress is measured.
	SetStrict(ctx context.Context, applicationID, id string, strict bool, by string) (BrowserContextView, error)
	// ClearPin clears one of an application's strict contexts' pin (#1565), audited, so its next
	// measured session pins it anew: ErrNoContext for none and for another application's.
	ClearPin(ctx context.Context, applicationID, id, by string) (BrowserContextView, error)
	// Runs is a page of one of an application's contexts' runs (#1565), at most limit from before
	// after, newest first, and the place the next page starts, nil at the last: another
	// application's context has none.
	Runs(ctx context.Context, applicationID, id string, after alloc.ContextRunPlace, limit int) (
		[]browser.ContextRun, *alloc.ContextRunPlace, error)
	// Relogins is an application's re-login report over the window before now (#1565):
	// ErrReloginTooManyRuns where its keep-alives ran more often in the 30 days kept than one
	// report reads.
	Relogins(ctx context.Context, applicationID string, window time.Duration) (browser.ReloginReport, error)
}

// ContextCreate is a context's creation as the API asks it.
type ContextCreate struct {
	ApplicationID, KeyID, ExternalID, EgressPool string
	// Identity is the identity its sessions choose, as one JSON object; nil is the
	// controller's default.
	Identity []byte
	Stealth  bool
	// AllowedHosts is the context's own list of the hosts its sessions may reach (#1031),
	// nil for none.
	AllowedHosts []string
	// Strict is a context whose sessions leave only from its pin (#1565).
	Strict bool
}

// BrowserContextView is a context and what its status is read from.
type BrowserContextView struct {
	Context browser.Context
	Ready   *browser.Version
	Status  browser.Status
	// Identity is the identity its sessions run with, its chosen fields; GuestReport is
	// the guest's own fields its READY version's session reported: the guest's word.
	Identity, GuestReport map[string]any
	// Egress is its last address (#1565), nil with no READY version.
	Egress *browser.ContextEgress
}

// ContextExists is a context's external id the application has, naming the context that
// has it.
type ContextExists struct{ ID string }

func (e *ContextExists) Error() string {
	return "api: the application has a context of that external id"
}

// ContextNotReady is a start of a context whose save is in flight, answered with how long
// to wait before asking again.
type ContextNotReady struct {
	RetryAfter time.Duration
	// HostAway says the context's last session waits for a host the control plane cannot reach
	// now (#2557).
	HostAway bool
}

func (e *ContextNotReady) Error() string { return "api: the browser context's save is in flight" }

// The refusals of a context.
var (
	ErrContextsNotOffered = errors.New("api: this control plane keeps no browser contexts")
	ErrNoContext          = errors.New("api: no such browser context")
	ErrContextLocked      = errors.New("api: a persisting session holds the browser context")
	// ErrStrictNotOffered is a strict context where no session's egress is measured
	// (server.browsers.egress_probe), so none could ever be held to a pin.
	ErrStrictNotOffered = errors.New("api: this control plane measures no session's egress")
)

// The codes a context's refusal carries.
const (
	CodeContextExists = apiwire.CodeContextExists
	CodeContextLocked = apiwire.CodeContextLocked
)

// CreateBrowserContextRequest asks for a context.
type CreateBrowserContextRequest struct {
	// ExternalID is the application's own name for the context, one per standing context:
	// 1 to 256 bytes of printable UTF-8, no leading or trailing space, and no U+FFFD (the
	// character a decoder writes for a byte that is not UTF-8, so two malformed ids would be
	// one).
	ExternalID string `json:"external_id"`
	// Identity is the browser's chosen fields its sessions run with, as a session's
	// start takes them; absent is the control plane's default. The guest's own fields are
	// learned at its first save and pinned with it.
	Identity map[string]any `json:"identity,omitempty" nullable:"false"`
	// EgressPool is the egress the context prefers, recorded and not acted on yet.
	EgressPool string `json:"egress_pool,omitempty"`
	// Stealth is refused: it is not offered.
	Stealth bool `json:"stealth,omitempty"`
	// AllowedHosts is the context's own list of the only hosts its sessions may reach
	// (#1031), written once: exact DNS names, at most 64, within the application's list when
	// it has one. Absent, its sessions are held to the application's list alone.
	AllowedHosts []string `json:"allowed_hosts,omitempty" nullable:"false"`
	// StrictEgress makes the context strict (#1565): its sessions leave only from its pin, the
	// address its first measured session left from, and one seen from another address, or not
	// measured, is refused before its browser reaches anything. Refused 501 where this control
	// plane measures no session's egress.
	StrictEgress bool `json:"strict_egress,omitempty"`
}

// UpdateBrowserContextRequest changes a context's strictness (#1565).
type UpdateBrowserContextRequest struct {
	// StrictEgress makes the context strict, its pin its last address when that was measured, else
	// its next measured session's; or not strict, its pin cleared.
	StrictEgress *bool `json:"strict_egress"`
}

// BrowserContextResponse is one context, never its contents.
type BrowserContextResponse struct {
	ID         string `json:"id"`
	ExternalID string `json:"external_id"`
	// Status is empty (no version saved yet), ready, saving (a persisting session's save
	// is in flight), failed (its newest save failed; any READY version is kept) or
	// locked (a persisting session holds it).
	Status browser.Status `json:"status"`
	// Identity is the identity its sessions run with; GuestReport is the guest's own
	// fields its READY version's session reported: the guest's word.
	Identity    map[string]any `json:"identity,omitempty"`
	GuestReport map[string]any `json:"guest_report,omitempty"`
	// Chrome is the Chrome build the browser that saved its READY version reported, the
	// guest's word, which the control plane pins: no later save is on an older build.
	Chrome     string `json:"chrome,omitempty"`
	EgressPool string `json:"egress_pool,omitempty"`
	Stealth    bool   `json:"stealth"`
	CreatedAt  string `json:"created_at"`
	// DeletedAt is when it was deleted, answered by its deletion alone.
	DeletedAt string `json:"deleted_at,omitempty"`
	// Ready is its READY version, absent before one is saved.
	Ready *BrowserContextVersionResponse `json:"ready,omitempty"`
	// AllowedHosts is the context's own list of the hosts its sessions may reach (#1031),
	// absent for none, unless AllowedHostsUnreadable is set.
	AllowedHosts []string `json:"allowed_hosts,omitempty" nullable:"false"`
	// AllowedHostsUnreadable says the ledger holds a list of allowed hosts for the context
	// that billet did not write: none of its sessions starts, and only deleting it mends that.
	AllowedHostsUnreadable bool `json:"allowed_hosts_unreadable,omitempty"`
	// StrictEgress says its sessions leave only from EgressPin (#1565); EgressPin is empty until its
	// first measured session sets it, EgressPinnedAt when it was.
	StrictEgress   bool   `json:"strict_egress"`
	EgressPin      string `json:"egress_pin,omitempty"`
	EgressPinnedAt string `json:"egress_pinned_at,omitempty"`
	// LastEgress is the context's last address (#1565, ADR-062): the address billet measured the
	// session that wrote its READY version leave from, whose profile was saved from it. Its state
	// says when that session's address is unknown, which is never read from another run. Absent
	// before a READY version is saved.
	LastEgress *BrowserContextEgressResponse `json:"last_egress,omitempty"`
}

// BrowserContextVersionResponse is a context's READY version: when it was saved and how
// large its profile is.
type BrowserContextVersionResponse struct {
	ID      string `json:"id"`
	SavedAt string `json:"saved_at"`
	// SizeBytes is its profile's size before it was sealed.
	SizeBytes int64 `json:"size_bytes"`
}

// BrowserContextList is the contexts a lookup found: none or one.
type BrowserContextList struct {
	Contexts []BrowserContextResponse `json:"contexts"`
}

// contextRoutes are the routes of an application's browser contexts.
func contextRoutes() []Route {
	return []Route{
		{Method: http.MethodPost, Pattern: "/api/v1/browser/contexts", OperationID: "createBrowserContext",
			Summary:  "Record a browser context for the application, keyed by its own external id",
			Response: BrowserContextResponse{}, Status: http.StatusCreated, Request: CreateBrowserContextRequest{},
			Refusals: []int{http.StatusBadRequest, http.StatusConflict, http.StatusTooManyRequests,
				http.StatusNotImplemented}, ApplicationKey: true},
		{Method: http.MethodGet, Pattern: "/api/v1/browser/contexts", OperationID: "findBrowserContext",
			Summary: "The application's browser context of an external id, if it has one", Response: BrowserContextList{},
			Parameters: []Parameter{{Name: "external_id", Description: "the application's own name for the context",
				Required: true}},
			Refusals: []int{http.StatusBadRequest, http.StatusNotImplemented}, ApplicationKey: true},
		{Method: http.MethodGet, Pattern: "/api/v1/browser/contexts/{id}", OperationID: "getBrowserContext",
			Summary: "One of the application's browser contexts", Response: BrowserContextResponse{},
			PathParameter: "id", Refusals: []int{http.StatusNotFound, http.StatusNotImplemented}, ApplicationKey: true},
		{Method: http.MethodPatch, Pattern: "/api/v1/browser/contexts/{id}", OperationID: "updateBrowserContext",
			Summary: "Make one of the application's browser contexts strict, or not: its sessions leave only from " +
				"its pinned address",
			Response: BrowserContextResponse{}, Request: UpdateBrowserContextRequest{}, PathParameter: "id",
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusNotImplemented}, ApplicationKey: true},
		{Method: http.MethodDelete, Pattern: "/api/v1/browser/contexts/{id}/egress", OperationID: "clearBrowserContextEgress",
			Summary:  "Clear a strict browser context's pinned address, so its next measured session pins it anew",
			Response: BrowserContextResponse{}, PathParameter: "id",
			Refusals: []int{http.StatusNotFound, http.StatusNotImplemented}, ApplicationKey: true},
		{Method: http.MethodDelete, Pattern: "/api/v1/browser/contexts/{id}", OperationID: "deleteBrowserContext",
			Summary:  "Delete one of the application's browser contexts; its saved state is unreadable from then on",
			Response: BrowserContextResponse{}, PathParameter: "id",
			Refusals: []int{http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented}, ApplicationKey: true},
	}
}

var (
	refuseContextsNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane keeps no browser contexts"}
	refuseContextNotFound = &Refusal{http.StatusNotFound, CodeNotFound, "no such browser context"}
	refuseContextUnread   = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the browser context could not be read just now; try again"}
	refuseContextLocked = &Refusal{http.StatusConflict, CodeContextLocked,
		"a persisting session holds the browser context; release it first"}
	refuseStrictNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane measures no session's egress (server.browsers.egress_probe), so no context can be strict"}
)

// contextRoute is a context route: offered only where contexts are kept, to an
// application's key carrying browser:contexts.
func (a *API) contextRoute(h func(http.ResponseWriter, *http.Request, *webauth.Grant),
) func(http.ResponseWriter, *http.Request, *webauth.Grant) {
	return func(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
		if a.contexts == nil {
			a.writeRefusal(w, refuseContextsNotOffered)

			return
		}

		if refused := RequireApplication(g, webauth.ScopeBrowserContexts); refused != nil {
			a.writeRefusal(w, refused)

			return
		}

		h(w, r, g)
	}
}

func (a *API) createBrowserContext(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	var req CreateBrowserContextRequest
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	// A NULL BODY OR NO EXTERNAL ID names no context.
	if req.ExternalID == "" {
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest, "external_id names the context"})

		return
	}

	create := ContextCreate{ApplicationID: g.Principal.ApplicationID, KeyID: g.Principal.KeyID,
		ExternalID: req.ExternalID, EgressPool: req.EgressPool, Stealth: req.Stealth, AllowedHosts: req.AllowedHosts,
		Strict: req.StrictEgress}

	if req.Identity != nil {
		raw, err := json.Marshal(req.Identity)
		if err != nil {
			a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest, "identity is one JSON object"})

			return
		}

		create.Identity = raw
	}

	v, err := a.contexts.Create(r.Context(), create)

	if exceeded, ok := errors.AsType[*application.Exceeded](err); ok {
		WriteQuotaRefusal(w, exceeded)

		return
	}

	if exists, ok := errors.AsType[*ContextExists](err); ok {
		// THE CONTEXT THAT HAS THE EXTERNAL ID IS NAMED, so a caller that lost its answer
		// finds what it made.
		WriteJSON(w, http.StatusConflict, ErrorResponse{Error: ErrorBody{Code: CodeContextExists,
			Message: "the application has a context of that external id", ContextID: exists.ID}})

		return
	}

	if err != nil {
		a.writeRefusal(w, contextRefusal(err))

		return
	}

	WriteJSON(w, http.StatusCreated, contextResponse(v))
}

func (a *API) findBrowserContext(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	externalID := r.URL.Query().Get("external_id")
	if externalID == "" {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "external_id names the context")

		return
	}

	v, err := a.contexts.ByExternalID(r.Context(), g.Principal.ApplicationID, externalID)

	switch {
	case errors.Is(err, ErrNoContext):
		WriteJSON(w, http.StatusOK, BrowserContextList{Contexts: []BrowserContextResponse{}})
	case err != nil:
		a.writeRefusal(w, contextRefusal(err))
	default:
		WriteJSON(w, http.StatusOK, BrowserContextList{Contexts: []BrowserContextResponse{contextResponse(v)}})
	}
}

func (a *API) getBrowserContext(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	v, refused := a.ownContext(r.Context(), g, r.PathValue("id"))
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, contextResponse(v))
}

func (a *API) deleteBrowserContext(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	// THE CONTEXT AS IT STOOD WHERE IT WAS DELETED, and when: what a caller that lost its
	// answer reads of what it removed. Another application's is none, told by the deletion.
	v, err := a.contexts.Delete(r.Context(), g.Principal.ApplicationID, r.PathValue("id"),
		application.ActorKey(g.Principal.ApplicationID, g.Principal.KeyID))
	if err != nil {
		a.writeRefusal(w, contextRefusal(err))

		return
	}

	out := contextResponse(v)
	out.DeletedAt = timeStamp(v.Context.DeletedAt)

	WriteJSON(w, http.StatusOK, out)
}

func (a *API) updateBrowserContext(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	var req UpdateBrowserContextRequest
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	if req.StrictEgress == nil {
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest, "strict_egress names the change"})

		return
	}

	v, err := a.contexts.SetStrict(r.Context(), g.Principal.ApplicationID, r.PathValue("id"), *req.StrictEgress,
		application.ActorKey(g.Principal.ApplicationID, g.Principal.KeyID))
	if err != nil {
		a.writeRefusal(w, contextRefusal(err))

		return
	}

	WriteJSON(w, http.StatusOK, contextResponse(v))
}

func (a *API) clearBrowserContextEgress(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	v, err := a.contexts.ClearPin(r.Context(), g.Principal.ApplicationID, r.PathValue("id"),
		application.ActorKey(g.Principal.ApplicationID, g.Principal.KeyID))
	if err != nil {
		a.writeRefusal(w, contextRefusal(err))

		return
	}

	WriteJSON(w, http.StatusOK, contextResponse(v))
}

// ownContext is context id when it is g's application's: another application's is one
// that does not exist.
func (a *API) ownContext(ctx context.Context, g *webauth.Grant, id string) (BrowserContextView, *Refusal) {
	v, err := a.contexts.Context(ctx, g.Principal.ApplicationID, id)

	switch {
	case errors.Is(err, ErrNoContext):
		return BrowserContextView{}, refuseContextNotFound
	case err != nil:
		return BrowserContextView{}, refuseContextUnread
	case v.Context.ApplicationID != g.Principal.ApplicationID:
		return BrowserContextView{}, refuseContextNotFound
	}

	return v, nil
}

// contextRefusal is a Contexts error in billet's words.
func contextRefusal(err error) *Refusal {
	if refusal, ok := errors.AsType[*BrowserRefusal](err); ok {
		return &Refusal{http.StatusBadRequest, CodeBadRequest, refusal.Reason}
	}

	switch {
	case errors.Is(err, ErrContextsNotOffered):
		return refuseContextsNotOffered
	case errors.Is(err, ErrStrictNotOffered):
		return refuseStrictNotOffered
	case errors.Is(err, ErrNoContext):
		return refuseContextNotFound
	case errors.Is(err, ErrContextLocked):
		return refuseContextLocked
	case errors.Is(err, ErrNoApplication):
		return refuseApplicationGone
	case errors.Is(err, ErrAllowedHostsUnreadable):
		return refuseAllowedHostsUnreadable
	default:
		return refuseContextUnread
	}
}

// writeContextNotReady answers a start of a context whose save is in flight: 409
// context_not_ready, and a Retry-After in whole seconds, rounded up.
func writeContextNotReady(w http.ResponseWriter, e *ContextNotReady) {
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((e.RetryAfter+time.Second-1)/time.Second)))
	}

	why := "the browser context's save is in flight; ask again once it settles"
	if e.HostAway {
		why = "the browser context's last session was released, and it is waiting for its host, which is away, to " +
			"save it, if it has not yet, and stop; no session is using the context; ask again once its host is back"
	}

	WriteError(w, http.StatusConflict, CodeContextNotReady, why)
}

// contextResponse is v as the API answers it.
func contextResponse(v BrowserContextView) BrowserContextResponse {
	c := v.Context

	out := BrowserContextResponse{ID: c.ID, ExternalID: c.ExternalID, Status: v.Status,
		Identity: v.Identity, GuestReport: v.GuestReport, Chrome: c.PinnedChrome, EgressPool: c.EgressPool,
		Stealth: c.Stealth, CreatedAt: timeStamp(c.CreatedAt), AllowedHosts: c.AllowedHosts,
		AllowedHostsUnreadable: c.AllowedHostsUnreadable, LastEgress: contextEgressResponse(v.Egress),
		StrictEgress: c.Strict, EgressPin: c.EgressPin, EgressPinnedAt: timeStamp(c.EgressPinnedAt)}

	if r := v.Ready; r != nil {
		out.Ready = &BrowserContextVersionResponse{ID: r.ID, SavedAt: timeStamp(r.SettledAt), SizeBytes: r.PlainSize}
	}

	return out
}
