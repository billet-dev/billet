package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/webauth"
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

// AuditRecordResponse is one record of the audit.
type AuditRecordResponse struct {
	ID string `json:"id"`
	// At is when it happened, RFC 3339 on billet's clock: for a key's use or a live view's
	// opens, the minute they were counted in.
	At string `json:"at"`
	// Kind is what was done: key_used, session_started, session_ended, context_created,
	// context_read, context_written, context_deleted, live_view_minted, live_view_revoked,
	// live_view_opened, or one done to the application itself (application_created,
	// quotas_changed, key_created, key_revoked, embed_origins, webhook_set, and the rest).
	Kind string `json:"kind"`
	// Subject is what it was done to: a session, a context, a live view's token or a key by
	// its id, or for a key's use the route by its pattern, never the path asked.
	Subject string `json:"subject,omitempty"`
	// KeyID and KeyPrefix are the key that asked, by its id and its listed prefix.
	KeyID     string `json:"key_id,omitempty"`
	KeyPrefix string `json:"key_prefix,omitempty"`
	// Actor is who acted: application (one of its keys), live_view (a live view's token's
	// holder), operator, or controller (billet itself, a timeout or a proof).
	Actor string `json:"actor"`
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
	// Next is the cursor of the next page, absent when this one is the range's last.
	Next string `json:"next,omitempty"`
}

func auditRoutes() []Route {
	return []Route{
		{Method: http.MethodGet, Pattern: "/api/v1/audit", OperationID: "listAudit",
			Summary:  "The application's audit over a range of time, in order: who did what with its keys, sessions, contexts and live views, and from where",
			Response: AuditList{}, Parameters: []Parameter{
				{Name: "since", Description: "the range's start, inclusive", Format: "date-time"},
				{Name: "until", Description: "the range's end, exclusive, at most two minutes ago, while the last " +
					"minutes' counts are still being written; absent, two minutes ago", Format: "date-time"},
				{Name: "cursor", Description: "the last page's next, for the same range"},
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

	page, refused := a.auditPage(r)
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

	out := AuditList{Records: make([]AuditRecordResponse, 0, len(records))}

	for i := range records {
		rec := &records[i]

		// THE GRANT'S OWN APPLICATION ALONE, held again here whatever the read answered.
		if rec.ApplicationID != g.Principal.ApplicationID {
			a.writeRefusal(w, refuseAuditUnread)

			return
		}

		out.Records = append(out.Records, AuditRecordResponse{ID: rec.ID, At: rec.At.UTC().Format(time.RFC3339Nano),
			Kind: rec.Kind, Subject: rec.Subject, KeyID: rec.KeyID, KeyPrefix: rec.KeyPrefix, Actor: actorClass(rec),
			Source: rec.Source, Uses: rec.Uses})
	}

	if len(records) == page.limit {
		last := &records[len(records)-1]
		out.Next = a.encodeAuditCursor(auditCursorJSON{At: last.At.UTC().Format(time.RFC3339Nano), ID: last.ID,
			Since: page.since.UTC().Format(time.RFC3339Nano), Until: page.until.UTC().Format(time.RFC3339Nano)})
	}

	WriteJSON(w, http.StatusOK, out)
}

// actorClass is who a record says acted, as an application may read it: never which
// operator's account on the host, nor any other words.
func actorClass(r *alloc.AuditRecord) string {
	switch {
	case r.Actor == application.ActorController:
		return "controller"
	case strings.HasPrefix(r.Actor, "application "):
		return "application"
	case strings.HasPrefix(r.Actor, "live view "):
		return "live_view"
	case r.Actor == "operator" || strings.HasPrefix(r.Actor, "operator "):
		return "operator"
	}

	return "other"
}

// auditPageOf is a page of the audit as a request asks it.
type auditPageOf struct {
	since, until time.Time
	after        alloc.AuditPlace
	limit        int
}

// auditPage reads a page's range, cursor and size, holding the range's end at least
// application.AuditSettle ago, so no page answers a minute whose counts are still being
// written.
func (a *API) auditPage(r *http.Request) (auditPageOf, *Refusal) {
	q := r.URL.Query()
	settled := a.now().Add(-application.AuditSettle)

	var page auditPageOf

	since, err := time.Parse(time.RFC3339, q.Get("since"))
	if err != nil {
		return page, &Refusal{http.StatusBadRequest, CodeBadRequest, "since is the range's start, RFC 3339"}
	}

	until := settled

	if raw := q.Get("until"); raw != "" {
		if until, err = time.Parse(time.RFC3339, raw); err != nil {
			return page, &Refusal{http.StatusBadRequest, CodeBadRequest, "until is the range's end, RFC 3339"}
		}

		if until.After(settled) {
			return page, &Refusal{http.StatusBadRequest, CodeBadRequest, "until is at most " +
				application.AuditSettle.String() + " ago: the last minutes' counts are still being written"}
		}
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

	if raw := q.Get("cursor"); raw != "" {
		c, ok := a.decodeAuditCursor(raw)
		if !ok || c.Since != since.UTC().Format(time.RFC3339Nano) || c.Until != until.UTC().Format(time.RFC3339Nano) {
			return page, &Refusal{http.StatusBadRequest, CodeBadRequest,
				"cursor is not one this list handed out for this range; start the range again"}
		}

		at, err := time.Parse(time.RFC3339Nano, c.At)
		if err != nil {
			return page, &Refusal{http.StatusBadRequest, CodeBadRequest,
				"cursor is not one this list handed out for this range; start the range again"}
		}

		page.after = alloc.AuditPlace{At: at, ID: c.ID}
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

// encodeAuditCursor is c sealed under this process's key, as the jobs' list seals its
// own: a cursor from before a restart is refused, and the range begun again.
func (a *API) encodeAuditCursor(c auditCursorJSON) string {
	body, err := json.Marshal(c)
	if err != nil {
		return ""
	}

	nonce := make([]byte, a.cursors.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return ""
	}

	return base64.RawURLEncoding.EncodeToString(a.cursors.Seal(nonce, nonce, body, nil))
}

func (a *API) decodeAuditCursor(s string) (auditCursorJSON, bool) {
	sealed, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(sealed) > 512 || len(sealed) < a.cursors.NonceSize() {
		return auditCursorJSON{}, false
	}

	n := a.cursors.NonceSize()

	body, err := a.cursors.Open(nil, sealed[:n], sealed[n:], nil)
	if err != nil {
		return auditCursorJSON{}, false
	}

	var c auditCursorJSON
	if err := json.Unmarshal(body, &c); err != nil || c.At == "" || c.ID == "" {
		return auditCursorJSON{}, false
	}

	return c, true
}
