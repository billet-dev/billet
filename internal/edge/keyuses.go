package edge

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/webauth"
)

// AN APPLICATION'S KEY'S USE, AUDITED (#1029): each request a key made of the API, by the
// route's pattern and never the path asked, its method, the status it was answered and
// where it came from, counted a minute at a time off the request's path and written in
// one record for each, so a busy key is no ledger write a request.

// KeyUse is how many times, in one minute, one key asked one route by one method from
// one source and was answered one status.
type KeyUse struct {
	ApplicationID, KeyID, Method, Route, Source string
	Status                                      int
	Minute                                      time.Time
	Uses                                        int64
}

// KeyUseStore records keys' uses, each added to its minute's record: at most once, so a
// write whose commit went unanswered is reported dropped and may also have been kept.
type KeyUseStore interface {
	RecordKeyUses(ctx context.Context, uses []KeyUse) error
}

// AuditObserver is told how many keys' uses the edge could not record;
// internal/metrics satisfies it without importing the edge.
type AuditObserver interface {
	AuditUsesDropped(n int)
}

// The bounds of counting keys' uses: the tuples held between writes, how often they are
// written, and each write's budget.
const (
	keyUsesHeld       = 10000
	keyUsesFlushEvery = 10 * time.Second
	keyUsesBudget     = 5 * time.Second
)

// KeyUseSettle is how long after a minute ends its keys' uses may still be written: the
// export answers no range ending later than that ago, so what it answers is whole.
const KeyUseSettle = keyUsesFlushEvery + keyUsesBudget + time.Minute

// RouteUnmatched is what a key's use of no route of the API is recorded as: never the
// path it asked.
const RouteUnmatched = "unmatched"

// keyUseTuple is what one count of a key's uses is kept by.
type keyUseTuple struct {
	applicationID, keyID, method, route, source string
	status                                      int
	minute                                      time.Time
}

// keyUses is the uses counted since the last write.
type keyUses struct {
	mu   sync.Mutex
	held map[keyUseTuple]int64
}

// keyUsesOn says keys' uses are recorded.
func (s *Server) keyUsesOn() bool {
	return s.applicationsOn() && s.opts.Applications.Uses != nil
}

// countKeyUses wraps the API: once a request an application's key made is answered, its
// use is counted by the route's pattern the API matched, its method, its status and its
// source.
func (s *Server) countKeyUses(next http.Handler) http.Handler {
	if !s.keyUsesOn() {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w}

		next.ServeHTTP(sw, r)

		g, ok := webauth.GrantFrom(r.Context())
		if !ok || !g.IsApplication() {
			return
		}

		// THE PATTERN THE API'S ROUTER MATCHED, written on the request it was handed:
		// never the path, which may carry anything the caller wrote.
		route := r.Pattern
		if route == "" {
			route = RouteUnmatched
		}

		s.countKeyUse(keyUseTuple{applicationID: g.Principal.ApplicationID, keyID: g.Principal.KeyID,
			method: methodWord(r.Method), route: route, source: application.SourceFrom(r.Context()),
			status: sw.answered(r), minute: s.opts.Now().UTC().Truncate(time.Minute)})
	})
}

// methodWord is a request's method as the audit keeps it: one HTTP defines, or "other".
func methodWord(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
		http.MethodOptions:
		return m
	}

	return "OTHER"
}

// countKeyUse counts one use, or, where the tuples held are at their bound and it is a
// new one, reports it dropped.
func (s *Server) countKeyUse(t keyUseTuple) {
	s.uses.mu.Lock()

	if s.uses.held == nil {
		s.uses.held = map[keyUseTuple]int64{}
	}

	if _, ok := s.uses.held[t]; !ok && len(s.uses.held) >= keyUsesHeld {
		s.uses.mu.Unlock()
		s.usesDropped(1)

		return
	}

	s.uses.held[t]++
	s.uses.mu.Unlock()
}

// usesDropped reports n uses the edge could not record.
func (s *Server) usesDropped(n int) {
	if n <= 0 {
		return
	}

	if o := s.opts.Applications.Observer; o != nil {
		o.AuditUsesDropped(n)
	}

	s.opts.Log.Warn("an application's keys' uses could not all be recorded; the audit counts fewer",
		"uses", n)
}

// RecordKeyUses writes the keys' uses counted, every keyUsesFlushEvery and once more as
// ctx ends, until ctx ends.
func (s *Server) RecordKeyUses(ctx context.Context) {
	if !s.keyUsesOn() {
		return
	}

	tick := time.NewTicker(keyUsesFlushEvery)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			// WHAT WAS COUNTED LAST IS WRITTEN on the way out, within its budget, on a
			// context of its own, since ctx has ended.
			final, cancel := context.WithTimeout(context.WithoutCancel(ctx), keyUsesBudget)
			s.flushKeyUses(final)
			cancel()

			return
		case <-tick.C:
			flush, cancel := context.WithTimeout(ctx, keyUsesBudget)
			s.flushKeyUses(flush)
			cancel()
		}
	}
}

// flushKeyUses writes what was counted since the last write, once: a write that fails is
// reported dropped, never counted again.
func (s *Server) flushKeyUses(ctx context.Context) {
	s.uses.mu.Lock()
	held := s.uses.held
	s.uses.held = nil
	s.uses.mu.Unlock()

	if len(held) == 0 {
		return
	}

	uses := make([]KeyUse, 0, len(held))
	total := 0

	for t, n := range held {
		uses = append(uses, KeyUse{ApplicationID: t.applicationID, KeyID: t.keyID, Method: t.method, Route: t.route,
			Source: t.source, Status: t.status, Minute: t.minute, Uses: n})
		total += int(n)
	}

	if err := s.opts.Applications.Uses.RecordKeyUses(ctx, uses); err != nil {
		s.opts.Log.Warn("an application's keys' uses could not be recorded", "error", err)
		s.usesDropped(total)
	}
}

// statusWriter remembers the status a handler answered.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}

	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}

	return w.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the writer it wraps.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// answered is the status written to r: where the handler wrote none, 101 for an upgrade
// it hijacked (a stream a key opened, counted once it ends), and 200 otherwise.
func (w *statusWriter) answered(r *http.Request) int {
	switch {
	case w.status != 0:
		return w.status
	case strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
		return http.StatusSwitchingProtocols
	}

	return http.StatusOK
}
