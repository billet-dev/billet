package edge

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/webauth"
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

// KeyUseStore records keys' uses, each added to its minute's record, and answers how many
// it recorded: at most once, so a write whose commit went unanswered is reported dropped
// and may also have been kept.
type KeyUseStore interface {
	RecordKeyUses(ctx context.Context, uses []KeyUse) (int64, error)
}

// AuditObserver is told how many keys' uses the edge could not record;
// internal/metrics satisfies it without importing the edge.
type AuditObserver interface {
	AuditUsesDropped(n int)
}

// The bounds of counting keys' uses: the tuples held between writes; what one key's
// minute may make records of, however often its uses are written (the sources it keeps,
// its records by route with a source, by source alone, and by route without a source,
// then one for each status); how often they are written; and each write's budget.
const (
	keyUsesHeld                 = 10000
	keyUsesSourcesAKeyAMinute   = 32
	keyUsesRoutedAKeyAMinute    = 32
	keyUsesBySourceAKeyAMinute  = 32
	keyUsesUnsourcedAKeyAMinute = 32
	keyUsesFlushEvery           = 10 * time.Second
	keyUsesBudget               = 5 * time.Second
)

// RouteUnmatched is what a key's use of no route of the API is recorded as: never the
// path it asked.
const RouteUnmatched = "unmatched"

// RouteOverflow is what a key's uses past its minute's records are counted as, by their
// status alone: no route a router names.
const RouteOverflow = "overflow"

// keyUseTuple is what one count of a key's uses is kept by.
type keyUseTuple struct {
	applicationID, keyID, method, route, source string
	status                                      int
	minute                                      time.Time
}

// keyMinute is one key's minute.
type keyMinute struct {
	applicationID, keyID string
	minute               time.Time
}

// keyAdmitted is what one key's minute has made a record of, across writes: its tuples,
// the sources it keeps, and how many of its records are of each sort.
type keyAdmitted struct {
	tuples                      map[keyUseTuple]bool
	sources                     map[string]bool
	routed, bySource, unsourced int
}

// keyUses is the uses counted since the last write, and what each key's minute has
// made a record of.
type keyUses struct {
	mu       sync.Mutex
	held     map[keyUseTuple]int64
	admitted map[keyMinute]*keyAdmitted
	// dropped is how many uses were not counted since the last write.
	dropped int
	// inflight is how many requests a key made are being answered and not yet counted,
	// and idle is closed when the last of them is, while the last write waits for them.
	inflight int
	idle     chan struct{}
	// finished says the last write was made: anything counted after it is reported
	// dropped at once, and the first of them said in the log.
	finished, saidLate bool
	// latest is the latest minute a use was stamped in.
	latest time.Time
}

// keyUsesOn says keys' uses are recorded.
func (s *Server) keyUsesOn() bool {
	return s.applicationsOn() && s.opts.Applications.Uses != nil
}

// keyUsesInFlight wraps what counts keys' uses from outside its authentication: a request
// is in flight from before it is authenticated until it is counted, which the last write
// waits for, so neither one still being authenticated nor a stream ending inside its
// handler is missed by it.
func (s *Server) keyUsesInFlight(next http.Handler) http.Handler {
	if !s.keyUsesOn() {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.enterKeyUse()
		defer s.leaveKeyUse()

		next.ServeHTTP(w, r)
	})
}

// countKeyUses wraps the API: once a request an application's key made is answered, its
// use is counted by the route's pattern the API matched, its method, its status and its
// source.
func (s *Server) countKeyUses(next http.Handler) http.Handler {
	if !s.keyUsesOn() {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// THE REQUEST THE API IS HANDED, whose router writes the pattern it matched on it,
		// carrying where a handler that takes the connection says what it answered.
		hijacked := &hijackedAnswer{}
		r = r.WithContext(context.WithValue(r.Context(), hijackedAnswerKey{}, hijacked))
		sw := &statusWriter{ResponseWriter: w, hijacked: hijacked}

		// COUNTED HOWEVER THE HANDLER ENDS, a panic among them (500 where nothing was
		// written), which goes on as it was: the count runs as it unwinds, recovering
		// nothing.
		returned := false

		defer func() { s.countAnswered(r, sw, !returned) }()

		next.ServeHTTP(sw, r)

		returned = true
	})
}

// countAnswered counts the use r was, if an application's key made it.
func (s *Server) countAnswered(r *http.Request, sw *statusWriter, panicked bool) {
	g, ok := webauth.GrantFrom(r.Context())
	if !ok || !g.IsApplication() {
		return
	}

	s.countKeyUse(keyUseTuple{applicationID: g.Principal.ApplicationID, keyID: g.Principal.KeyID,
		method: methodWord(r.Method), route: routeOf(r), source: application.SourceFrom(r.Context()),
		status: sw.answered(panicked)})
}

// hijackedAnswerKey is the context key of a request's hijackedAnswer.
type hijackedAnswerKey struct{}

// hijackedAnswer is the status a handler wrote on a connection it took from net/http,
// which no ResponseWriter sees.
type hijackedAnswer struct{ status atomic.Int32 }

// answeredOnConnection records that the handler of ctx's request wrote status on the
// connection it took, where its use is counted.
func answeredOnConnection(ctx context.Context, status int) {
	if h, ok := ctx.Value(hijackedAnswerKey{}).(*hijackedAnswer); ok {
		h.status.Store(int32(status))
	}
}

// enterKeyUse and leaveKeyUse bracket a request from before it is authenticated until it
// is counted.
func (s *Server) enterKeyUse() {
	s.uses.mu.Lock()
	s.uses.inflight++
	s.uses.mu.Unlock()
}

func (s *Server) leaveKeyUse() {
	s.uses.mu.Lock()
	defer s.uses.mu.Unlock()

	s.uses.inflight--
	if s.uses.inflight == 0 && s.uses.idle != nil {
		close(s.uses.idle)
		s.uses.idle = nil
	}
}

// routeOf is the pattern the API's router matched, written on the request it was handed:
// never the path, which may carry anything the caller wrote. A CONNECT is recorded as
// unmatched, since the router's redirect of one names the path it asked as its pattern.
func routeOf(r *http.Request) string {
	if r.Pattern == "" || r.Method == http.MethodConnect {
		return RouteUnmatched
	}

	return r.Pattern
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

// countKeyUse counts one use, under the tuple its key's minute places it as; past
// keyUsesHeld tuples held, a new one is dropped and reported at the next write, its place
// never taken; and after the last write, reported dropped at once.
func (s *Server) countKeyUse(t keyUseTuple) {
	s.uses.mu.Lock()

	if s.uses.finished {
		say := !s.uses.saidLate
		s.uses.saidLate = true
		s.uses.mu.Unlock()

		if o := s.opts.Applications.Observer; o != nil {
			o.AuditUsesDropped(1)
		}

		if say {
			s.opts.Log.Warn("an application's key was used after the edge's last write of its keys' uses; " +
				"such uses are counted dropped")
		}

		return
	}

	defer s.uses.mu.Unlock()

	// ITS MINUTE STAMPED UNDER THE LOCK, and never before the latest stamped: a minute a
	// write has forgotten is never counted in again, so its records stay within their bound
	// even where the clock steps back.
	if t.minute.IsZero() {
		t.minute = s.opts.Now().UTC().Truncate(time.Minute)
		if t.minute.Before(s.uses.latest) {
			t.minute = s.uses.latest
		}

		s.uses.latest = t.minute
	}

	if s.uses.held == nil {
		s.uses.held = map[keyUseTuple]int64{}
	}

	p := s.uses.place(t)

	if _, ok := s.uses.held[p.tuple]; !ok && len(s.uses.held) >= keyUsesHeld {
		s.uses.dropped++

		return
	}

	p.take()
	s.uses.held[p.tuple]++
}

// keyPlace is where a use is counted in its key's minute, and what counting it there
// takes of the minute's records.
type keyPlace struct {
	tuple  keyUseTuple
	minute *keyAdmitted
	// source is the address whose use this is recorded with, or empty; sort is the count
	// of records of its sort it adds one to, or nil for a record the minute already has.
	source string
	sort   *int
}

// take counts the place's record among its minute's, and its address among those its
// minute keeps.
func (p keyPlace) take() {
	if p.sort == nil {
		return
	}

	*p.sort++
	p.minute.tuples[p.tuple] = true

	if p.source != "" {
		p.minute.sources[p.source] = true
	}
}

// place is where t is counted, bounding the records its key's minute makes however often
// they are written; taking it is the caller's, once the use is held. The minute's first
// keyUsesSourcesAKeyAMinute addresses keep theirs: a use from one is t itself while the
// minute has fewer than keyUsesRoutedAKeyAMinute records by route with an address, then by
// its address and status alone (route overflow) while fewer than
// keyUsesBySourceAKeyAMinute of those, or whatever their number for an address with no
// record yet, so another address using the key is recorded with it however busy the key's
// own client is. Past those addresses, or those records, t is counted without its address:
// by its route while fewer than keyUsesUnsourcedAKeyAMinute of those, then by its status
// alone. A key keeps its count, and makes at most some hundred and sixty records a minute
// and one more a status. Called holding mu.
func (u *keyUses) place(t keyUseTuple) keyPlace {
	if u.admitted == nil {
		u.admitted = map[keyMinute]*keyAdmitted{}
	}

	km := keyMinute{applicationID: t.applicationID, keyID: t.keyID, minute: t.minute}

	a := u.admitted[km]
	if a == nil {
		a = &keyAdmitted{tuples: map[keyUseTuple]bool{}, sources: map[string]bool{}}
		u.admitted[km] = a
	}

	if a.tuples[t] {
		return keyPlace{tuple: t, minute: a}
	}

	if t.source != "" && (a.sources[t.source] || len(a.sources) < keyUsesSourcesAKeyAMinute) {
		if a.routed < keyUsesRoutedAKeyAMinute {
			return keyPlace{tuple: t, minute: a, source: t.source, sort: &a.routed}
		}

		bySource := t
		bySource.method, bySource.route = "OTHER", RouteOverflow

		if a.tuples[bySource] {
			return keyPlace{tuple: bySource, minute: a}
		}

		if a.bySource < keyUsesBySourceAKeyAMinute || !a.sources[t.source] {
			return keyPlace{tuple: bySource, minute: a, source: t.source, sort: &a.bySource}
		}
	}

	t.source = ""

	if a.tuples[t] {
		return keyPlace{tuple: t, minute: a}
	}

	if a.unsourced < keyUsesUnsourcedAKeyAMinute {
		return keyPlace{tuple: t, minute: a, sort: &a.unsourced}
	}

	t.method, t.route = "OTHER", RouteOverflow

	if a.tuples[t] {
		return keyPlace{tuple: t, minute: a}
	}

	var byStatus int

	return keyPlace{tuple: t, minute: a, sort: &byStatus}
}

// forgetMinutesBefore forgets what the key's minutes before minute admitted, called
// holding mu with the minute before the current one: no use is counted in a minute once
// the next has passed, since a use's minute is stamped under mu and never before the
// latest stamped.
func (u *keyUses) forgetMinutesBefore(minute time.Time) {
	for km := range u.admitted {
		if km.minute.Before(minute) {
			delete(u.admitted, km)
		}
	}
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

// RecordKeyUses writes the keys' uses counted every keyUsesFlushEvery, until ctx ends;
// FinishKeyUses writes the last of them. Each write has its budget on a context of its
// own, so ctx's end never cancels one already begun, whose uses were taken to be written.
// An edge that counts no key's uses has nothing to write, and waits for ctx's end all
// the same: it runs as a background task, whose early return is read as a failure.
func (s *Server) RecordKeyUses(ctx context.Context) {
	if !s.keyUsesOn() {
		<-ctx.Done()

		return
	}

	tick := time.NewTicker(keyUsesFlushEvery)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), keyUsesBudget)
			s.flushKeyUses(flush)
			cancel()
		}
	}
}

// FinishKeyUses makes the last write, once the edge serves nothing more: it waits, within
// keyUsesBudget, for the requests still being answered to be counted (a stream its stop
// closed is counted after its handler returns), then writes what was counted within a
// budget of its own, on contexts of their own since ctx may have ended. Anything counted
// after it is reported dropped.
func (s *Server) FinishKeyUses(ctx context.Context) {
	if !s.keyUsesOn() {
		return
	}

	wait, cancelWait := context.WithTimeout(context.WithoutCancel(ctx), keyUsesBudget)
	defer cancelWait()

	s.uses.mu.Lock()

	var idle chan struct{}

	if s.uses.inflight > 0 {
		if s.uses.idle == nil {
			s.uses.idle = make(chan struct{})
		}

		idle = s.uses.idle
	}

	s.uses.mu.Unlock()

	if idle != nil {
		select {
		case <-idle:
		case <-wait.Done():
		}
	}

	s.uses.mu.Lock()
	s.uses.finished = true
	s.uses.mu.Unlock()

	final, cancel := context.WithTimeout(context.WithoutCancel(ctx), keyUsesBudget)
	defer cancel()

	s.flushKeyUses(final)
}

// flushKeyUses writes what was counted since the last write, once: what the write did
// not record is reported dropped, never counted again.
func (s *Server) flushKeyUses(ctx context.Context) {
	s.uses.mu.Lock()
	held, dropped := s.uses.held, s.uses.dropped
	s.uses.held, s.uses.dropped = nil, 0
	s.uses.forgetMinutesBefore(s.opts.Now().UTC().Truncate(time.Minute).Add(-time.Minute))
	s.uses.mu.Unlock()

	s.usesDropped(dropped)

	if len(held) == 0 {
		return
	}

	uses := make([]KeyUse, 0, len(held))

	var total int64

	for t, n := range held {
		uses = append(uses, KeyUse{ApplicationID: t.applicationID, KeyID: t.keyID, Method: t.method, Route: t.route,
			Source: t.source, Status: t.status, Minute: t.minute, Uses: n})
		total += n
	}

	recorded, err := s.opts.Applications.Uses.RecordKeyUses(ctx, uses)
	if err != nil {
		s.opts.Log.Warn("an application's keys' uses could not be recorded", "error", err)
	}

	s.usesDropped(int(total - recorded))
}

// statusWriter remembers the status a handler answered, through the writer or on the
// connection it took.
type statusWriter struct {
	http.ResponseWriter
	status   int
	hijacked *hijackedAnswer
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

// answered is the status the handler wrote: through the writer, or on a connection it
// took (a stream's 101, counted once the stream ends, or its refusal); where it wrote
// none, 500 for a handler that panicked and 200 otherwise.
func (w *statusWriter) answered(panicked bool) int {
	switch {
	case w.status != 0:
		return w.status
	case w.hijacked != nil && w.hijacked.status.Load() != 0:
		return int(w.hijacked.status.Load())
	case panicked:
		return http.StatusInternalServerError
	}

	return http.StatusOK
}
