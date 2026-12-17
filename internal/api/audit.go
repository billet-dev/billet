package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/webauth"
)

// AN APPLICATION'S AUDIT (#1029): what was done with its keys, its browser sessions, its
// contexts and its live views' tokens, by whom and from where, read by a range of time.
// Never a page's content, an input, a value or a credential; and of an operator, only that
// one acted, never which account on the host.

// Audit is where the API reads an application's audit: the ledger, in a deployment.
type Audit interface {
	AuditRange(ctx context.Context, applicationID string, since, until time.Time, after alloc.AuditPlace,
		limit int) ([]alloc.AuditRecord, error)
}

// WithAudit serves an application's audit from a.
func WithAudit(a Audit) Option {
	return func(api *API) { api.audit = a }
}

// The bounds of a page of the audit.
const (
	auditListedDefault = 100
	auditListedMost    = 500
)

// AuditKind is what a record of the audit says was done: one of the application's own events or one of the
// audit's (internal/application's Events and AuditEvents, which a test holds this set to).
type AuditKind string

// The audit's kinds.
const (
	AuditApplicationCreated   AuditKind = "application_created"
	AuditApplicationRemoved   AuditKind = "application_removed"
	AuditQuotasChanged        AuditKind = "quotas_changed"
	AuditKeyCreated           AuditKind = "key_created"
	AuditKeyRevoked           AuditKind = "key_revoked"
	AuditEmbedOrigins         AuditKind = "embed_origins"
	AuditWebhookSet           AuditKind = "webhook_set"
	AuditWebhookSecretRotated AuditKind = "webhook_secret_rotated"
	AuditWebhookRemoved       AuditKind = "webhook_removed"
	AuditWebhookTested        AuditKind = "webhook_tested"
	AuditAllowedHosts         AuditKind = "allowed_hosts"
	AuditRecordHosts          AuditKind = "record_hosts"
	AuditKeyUsed              AuditKind = "key_used"
	AuditSessionStarted       AuditKind = "session_started"
	AuditSessionEnded         AuditKind = "session_ended"
	AuditSessionReleaseAsked  AuditKind = "session_release_asked"
	AuditContextCreated       AuditKind = "context_created"
	AuditContextRead          AuditKind = "context_read"
	AuditContextWritten       AuditKind = "context_written"
	AuditContextDeleted       AuditKind = "context_deleted"
	AuditContextEgressChanged AuditKind = "context_egress_changed"
	AuditLiveViewMinted       AuditKind = "live_view_minted"
	AuditLiveViewRevoked      AuditKind = "live_view_revoked"
	AuditLiveViewOpened       AuditKind = "live_view_opened"
)

// AuditActor is who a record says acted, as an application may read it: internal/application's
// ActorClasses, which a test holds this set to.
type AuditActor string

// The audit's actors.
const (
	AuditActorApplication AuditActor = "application"
	AuditActorLiveView    AuditActor = "live_view"
	AuditActorOperator    AuditActor = "operator"
	AuditActorController  AuditActor = "controller"
	AuditActorOther       AuditActor = "other"
)

// AuditMethod is the method a key's use asked by: one HTTP defines (net/http's, a literal each, which the
// API's document reads), or OTHER for any it does not.
type AuditMethod string

// The methods a key's use is counted by.
const (
	AuditMethodGet     AuditMethod = "GET"
	AuditMethodHead    AuditMethod = "HEAD"
	AuditMethodPost    AuditMethod = "POST"
	AuditMethodPut     AuditMethod = "PUT"
	AuditMethodPatch   AuditMethod = "PATCH"
	AuditMethodDelete  AuditMethod = "DELETE"
	AuditMethodOptions AuditMethod = "OPTIONS"
	AuditMethodOther   AuditMethod = "OTHER"
)

// auditMethods is every method a key's use may be counted by.
var auditMethods = []AuditMethod{AuditMethodGet, AuditMethodHead, AuditMethodPost, AuditMethodPut,
	AuditMethodPatch, AuditMethodDelete, AuditMethodOptions, AuditMethodOther}

// AuditRecordResponse is one record of the audit.
type AuditRecordResponse struct {
	ID string `json:"id"`
	// At is when it happened, RFC 3339 on billet's clock: for a key's use or a live view's
	// opens, the minute they were counted in.
	At string `json:"at"`
	// Kind is what was done: key_used, session_started (a key's start of a session,
	// recorded where it is asked, whether or not it then runs), session_release_asked,
	// session_ended, context_created, context_read, context_written, context_deleted,
	// context_egress_changed (its strictness or its pin, #1565), live_view_minted,
	// live_view_revoked, live_view_opened, or one done to the application itself
	// (application_created, quotas_changed, key_created, key_revoked, embed_origins,
	// webhook_set, and the rest).
	Kind AuditKind `json:"kind"`
	// Subject is what it was done to: a session, a context, a live view's token or a key by
	// its id, or for a key's use the route by its pattern, never the path asked.
	Subject string `json:"subject,omitempty"`
	// KeyID and KeyPrefix are the key the record is of, by its id and its listed prefix:
	// the key that asked, or for key_created and key_revoked the key made or revoked, which
	// an operator did.
	KeyID     string `json:"key_id,omitempty"`
	KeyPrefix string `json:"key_prefix,omitempty"`
	// Method and Status are a key's use's, for key_used alone: the method it asked by, one
	// HTTP defines or OTHER, and the status it was answered.
	Method AuditMethod `json:"method,omitempty"`
	Status int         `json:"status,omitempty"`
	// Actor is who acted: application (one of its keys), live_view (a live view's token's
	// holder), operator, or controller (billet itself, a timeout or a proof).
	Actor AuditActor `json:"actor"`
	// Source is the network address the request came from, as the edge saw it: a proxy's
	// where one stands in front. Absent for what no request asked.
	Source string `json:"source,omitempty"`
	// Uses is how many actions the record stands for: one, but for a key's use and a live
	// view's opens, which are one record a minute for each route, method, status and
	// source, or token and source.
	Uses int64 `json:"uses"`
}

// AuditList is a page of the audit, in the order of its records' times.
type AuditList struct {
	Records []AuditRecordResponse `json:"records" nullable:"false"`
	// Since and Until are the range the page is of, RFC 3339: Until the one asked, or the
	// settled past the first page was read at, which every later page of it keeps.
	Since string `json:"since"`
	Until string `json:"until"`
	// Next is the cursor of the next page, absent when this one is the range's last. It
	// carries the range's end, so a later page needs only the same since.
	Next string `json:"next,omitempty"`
}

func auditRoutes() []Route {
	return []Route{
		{Method: http.MethodGet, Pattern: "/api/v1/audit", OperationID: "listAudit",
			Summary:  "The application's audit over a range of time, in order: who did what with its keys, sessions, contexts and live views, and from where",
			Response: AuditList{}, Parameters: []Parameter{
				{Name: "since", Description: "the range's start, inclusive", Format: "date-time"},
				{Name: "until", Description: "the range's end, exclusive, at most " + application.AuditSettleWords +
					" ago, while the last minutes' counts are still being written; absent, " +
					application.AuditSettleWords + " ago, or with a cursor the end it carries", Format: "date-time"},
				{Name: "cursor", Description: "the last page's next, with the same since"},
				{Name: "limit", Description: "at most this many, 1 to 500; absent, 100", Format: "int32"},
			}, Refusals: []int{http.StatusBadRequest, http.StatusNotImplemented}, ApplicationKey: true},
	}
}

var (
	refuseAuditNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane's edge takes no applications' keys"}
	refuseAuditUnread = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the application's audit could not be read just now; try again"}
)

func (a *API) listAudit(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	// NOT OFFERED, TO EVERYONE ALIKE, where the edge takes no application's key.
	if a.audit == nil {
		a.writeRefusal(w, refuseAuditNotOffered)

		return
	}

	if refused := RequireApplication(g, webauth.ScopeAuditRead); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	page, refused := a.auditPage(r, g.Principal.ApplicationID)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	records, err := a.audit.AuditRange(r.Context(), g.Principal.ApplicationID, page.since, page.until, page.after,
		page.limit)
	if err != nil {
		a.writeRefusal(w, refuseAuditUnread)

		return
	}

	out := AuditList{Records: make([]AuditRecordResponse, 0, len(records)),
		Since: page.since.UTC().Format(time.RFC3339Nano), Until: page.until.UTC().Format(time.RFC3339Nano)}

	for i := range records {
		rec := &records[i]

		// THE GRANT'S OWN APPLICATION ALONE, held again here whatever the read answered.
		if rec.ApplicationID != g.Principal.ApplicationID {
			a.writeRefusal(w, refuseAuditUnread)

			return
		}

		resp := AuditRecordResponse{ID: rec.ID, At: rec.At.UTC().Format(time.RFC3339Nano),
			Kind: AuditKind(rec.Kind), Subject: rec.Subject, KeyID: rec.KeyID, KeyPrefix: rec.KeyPrefix,
			Actor: AuditActor(application.ActorClass(rec.Actor)), Source: rec.Source, Uses: rec.Uses}

		if rec.Kind == application.EventKeyUsed {
			resp.Method, resp.Status = keyUseOf(rec.Detail)
		}

		out.Records = append(out.Records, resp)
	}

	if len(records) == page.limit {
		last := &records[len(records)-1]
		out.Next = a.encodeAuditCursor(g.Principal.ApplicationID, auditCursorJSON{At: last.At.UTC().Format(time.RFC3339Nano), ID: last.ID,
			Since: out.Since, Until: out.Until})
	}

	WriteJSON(w, http.StatusOK, out)
}

// keyUseOf is the method and status a key's use's detail names, as alloc writes it ("GET
// 200"); nothing where it is not that.
func keyUseOf(detail string) (AuditMethod, int) {
	word, status, ok := strings.Cut(detail, " ")
	method := AuditMethod(word)
	if !ok || !slices.Contains(auditMethods, method) {
		return "", 0
	}

	n, err := strconv.Atoi(status)
	if err != nil || n < 100 || n > 999 {
		return "", 0
	}

	return method, n
}

// auditPageOf is a page of the audit as a request asks it.
type auditPageOf struct {
	since, until time.Time
	after        alloc.AuditPlace
	limit        int
}

// refuseAuditCursor refuses a cursor this list did not hand out for the range asked.
var refuseAuditCursor = &Refusal{http.StatusBadRequest, CodeBadRequest,
	"cursor is not one this list handed out for this range; start the range again"}

// auditPage reads a page's range, cursor and size. The range's end is held at least
// application.AuditSettle ago, so no page answers a minute whose counts are still being
// written; absent, it is that settled past, or with a cursor the end the cursor carries,
// so every page of a range reads the range its first did.
func (a *API) auditPage(r *http.Request, applicationID string) (auditPageOf, *Refusal) {
	q := r.URL.Query()
	settled := a.now().Add(-application.AuditSettle)

	var page auditPageOf

	since, err := time.Parse(time.RFC3339, q.Get("since"))
	if err != nil {
		return page, &Refusal{http.StatusBadRequest, CodeBadRequest, "since is the range's start, RFC 3339"}
	}

	until := settled
	asked := q.Get("until")

	if asked != "" {
		if until, err = time.Parse(time.RFC3339, asked); err != nil {
			return page, &Refusal{http.StatusBadRequest, CodeBadRequest, "until is the range's end, RFC 3339"}
		}

		if until.After(settled) {
			return page, &Refusal{http.StatusBadRequest, CodeBadRequest, "until is at most " +
				application.AuditSettleWords + " ago: the last minutes' counts are still being written"}
		}
	}

	if raw := q.Get("cursor"); raw != "" {
		c, ok := a.decodeAuditCursor(applicationID, raw)
		if !ok || c.Since != since.UTC().Format(time.RFC3339Nano) {
			return page, refuseAuditCursor
		}

		carried, err := time.Parse(time.RFC3339Nano, c.Until)
		if err != nil || (asked != "" && !carried.Equal(until)) {
			return page, refuseAuditCursor
		}

		at, err := time.Parse(time.RFC3339Nano, c.At)
		if err != nil {
			return page, refuseAuditCursor
		}

		until, page.after = carried, alloc.AuditPlace{At: at, ID: c.ID}
	}

	if !since.Before(until) {
		return page, &Refusal{http.StatusBadRequest, CodeBadRequest, "since is before until"}
	}

	page.since, page.until, page.limit = since, until, auditListedDefault

	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > auditListedMost {
			return page, &Refusal{http.StatusBadRequest, CodeBadRequest,
				"limit is a whole number from 1 to " + strconv.Itoa(auditListedMost)}
		}

		page.limit = n
	}

	return page, nil
}

// auditCursorJSON is a page's place, sealed with the range it is of.
type auditCursorJSON struct {
	At    string `json:"at"`
	ID    string `json:"id"`
	Since string `json:"since"`
	Until string `json:"until"`
}

// auditCursorBinding is what an audit cursor is sealed with beside its body: what it is
// a cursor of, and whose, so no other list's cursor under the same key, and no other
// application's, opens as one.
func auditCursorBinding(applicationID string) []byte {
	return []byte("audit\x00" + applicationID)
}

// encodeAuditCursor is c sealed under this process's key, as the jobs' list seals its
// own: a cursor from before a restart is refused, and the range begun again.
func (a *API) encodeAuditCursor(applicationID string, c auditCursorJSON) string {
	body, err := json.Marshal(c)
	if err != nil {
		return ""
	}

	nonce := make([]byte, a.cursors.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return ""
	}

	return base64.RawURLEncoding.EncodeToString(a.cursors.Seal(nonce, nonce, body, auditCursorBinding(applicationID)))
}

func (a *API) decodeAuditCursor(applicationID, s string) (auditCursorJSON, bool) {
	sealed, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(sealed) > 512 || len(sealed) < a.cursors.NonceSize() {
		return auditCursorJSON{}, false
	}

	n := a.cursors.NonceSize()

	body, err := a.cursors.Open(nil, sealed[:n], sealed[n:], auditCursorBinding(applicationID))
	if err != nil {
		return auditCursorJSON{}, false
	}

	var c auditCursorJSON
	if err := json.Unmarshal(body, &c); err != nil || c.At == "" || c.ID == "" {
		return auditCursorJSON{}, false
	}

	return c, true
}
