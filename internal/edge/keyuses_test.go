package edge

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/webauth"
)

// memUses records the keys' uses written, or answers err, saying it recorded
// recordFirst of them; and what context each write was handed.
type memUses struct {
	mu          sync.Mutex
	got         []KeyUse
	err         error
	recordFirst int64
	asks        int
	// deadlines and live are each write's context's deadline and whether it had ended.
	deadlines []time.Time
	live      []bool
}

func (m *memUses) RecordKeyUses(ctx context.Context, uses []KeyUse) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.asks++
	deadline, _ := ctx.Deadline()
	m.deadlines, m.live = append(m.deadlines, deadline), append(m.live, ctx.Err() == nil)

	// A WRITE ON A CONTEXT THAT ENDED records nothing, as the ledger's would.
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	if m.err != nil {
		return m.recordFirst, m.err
	}

	m.got = append(m.got, uses...)

	var n int64
	for _, u := range uses {
		n += u.Uses
	}

	return n, nil
}

func (m *memUses) recorded() ([]KeyUse, int) {
	m.mu.Lock()
	defer m.mu.Unlock()

	return append([]KeyUse(nil), m.got...), m.asks
}

// droppedCount counts the uses reported dropped.
type droppedCount struct {
	mu sync.Mutex
	n  int
}

func (d *droppedCount) AuditUsesDropped(n int) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.n += n
}

func (d *droppedCount) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.n
}

// usesServer is an edge that counts keys' uses into uses, reporting drops to dropped.
func usesServer(uses *memUses, dropped *droppedCount, now func() time.Time) *Server {
	return &Server{opts: Options{Now: now, Log: slog.New(slog.DiscardHandler),
		Applications: &ApplicationOptions{Store: newMemKeys(), Uses: uses, Observer: dropped}}}
}

// usesRig is an edge taking the tests' application's key in front of the API itself,
// counting its uses into uses.
type usesRig struct {
	*keyRig
	uses    *memUses
	dropped *droppedCount
}

func newUsesRig(t *testing.T) *usesRig {
	t.Helper()

	// THE RIG'S OWN CLOCK, which its sign-in and its store keep time by too.
	r := &keyRig{rig: newRig(t, nil), keys: newMemKeys()}
	ur := &usesRig{keyRig: r, uses: &memUses{}, dropped: &droppedCount{}}
	now := r.clock.Now

	theAPI, err := api.New(nil, nil, nil, nil, now)
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}

	srv, err := New(t.Context(), Options{Origin: origin, Secure: true, Lifetime: 12 * time.Hour,
		Recheck: 5 * time.Minute, Served: webauth.NewScope([]string{"acme"}, nil), Store: r.store, GitHub: r.gh,
		API: theAPI, Schema: []byte(`{}`), Now: now, Log: slog.New(slog.DiscardHandler),
		Applications: &ApplicationOptions{Store: r.keys, Uses: ur.uses, Observer: ur.dropped}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	r.srv, r.h = srv, srv.Handler()
	r.keys.add(appKey, ApplicationKey{ID: keyID, ApplicationID: appID, ApplicationName: "backend",
		CreatedAt: time.Unix(1, 0), Scopes: []string{webauth.ScopeAuditRead}})

	return ur
}

// A KEY'S USES OF THE API ARE COUNTED BY THE PATTERN THE API'S OWN ROUTER MATCHED, its
// method, its status and its source, never the path it asked: through the edge's handler
// and the API itself, so the pattern is the API's and not the edge's mount of it. A path
// the API has no route for is its catch-all's, a method HTTP does not define is "OTHER",
// and a person's request is no key's use.
func TestAKeysUsesAreCountedByTheRoutesPattern(t *testing.T) {
	t.Parallel()

	ur := newUsesRig(t)
	minute := ur.clock.Now().UTC().Truncate(time.Minute)

	for range 3 {
		if rec := ur.do(http.MethodGet, "/api/v1/audit?since=2026-12-01T00:00:00Z", bearer(appKey)); rec.Code !=
			http.StatusNotImplemented {
			t.Fatalf("the audit with none offered: %d %s", rec.Code, rec.Body)
		}
	}

	ur.do(http.MethodPost, "/api/v1/nothing/guest-said-this", bearer(appKey))
	ur.do("PROPFIND", "/api/v1/audit", bearer(appKey))

	// A PERSON'S, NO KEY'S, though it reaches the API through what counts a key's.
	if rec := ur.do(http.MethodGet, "/api/v1/audit", ur.signIn().send); rec.Code != http.StatusNotImplemented {
		t.Fatalf("a person's request was answered %d %s; want the API's own", rec.Code, rec.Body)
	}

	ur.srv.flushKeyUses(t.Context())

	got, _ := ur.uses.recorded()
	if len(got) != 3 {
		t.Fatalf("recorded %+v; want three tuples", got)
	}

	use := func(method, route string, status int, n int64) KeyUse {
		return KeyUse{ApplicationID: appID, KeyID: keyID, Method: method, Route: route, Source: "192.0.2.1",
			Status: status, Minute: minute, Uses: n}
	}

	want := map[string]KeyUse{
		"GET":     use("GET", "GET /api/v1/audit", http.StatusNotImplemented, 3),
		"POST":    use("POST", "/", http.StatusNotFound, 1),
		"OTHER /": use("OTHER", "/", http.StatusNotFound, 1),
	}

	for _, u := range got {
		key := u.Method
		if u.Method == "OTHER" {
			key += " " + u.Route
		}

		w, ok := want[key]
		if !ok {
			t.Errorf("recorded %+v, which no request made", u)

			continue
		}

		if u != w {
			t.Errorf("recorded %+v, want %+v", u, w)
		}
	}

	if ur.dropped.count() != 0 {
		t.Errorf("reported %d dropped", ur.dropped.count())
	}
}

// A CONNECT, AND A REQUEST NO ROUTER MATCHED, ARE RECORDED UNMATCHED: the router's
// redirect of a CONNECT names the path it asked as its pattern.
func TestAConnectsRouteIsNeverItsPath(t *testing.T) {
	t.Parallel()

	for method, pattern := range map[string]string{http.MethodConnect: "/guest-said-this/", http.MethodGet: ""} {
		r := httptest.NewRequestWithContext(t.Context(), method, "/", http.NoBody)
		r.Pattern = pattern

		if got := routeOf(r); got != RouteUnmatched {
			t.Errorf("a %s matched %q is recorded as %q; want %q", method, pattern, got, RouteUnmatched)
		}
	}
}

// A WRITE THAT FAILS IS REPORTED DROPPED, NEVER WRITTEN AGAIN, but for the uses it says it
// recorded; a new tuple past what is held between writes is dropped and reported once, at
// the next write, while one already held is still counted.
func TestKeysUsesTheEdgeCannotRecordAreReportedDropped(t *testing.T) {
	t.Parallel()

	uses, dropped := &memUses{err: errors.New("the ledger did not answer"), recordFirst: 1}, &droppedCount{}
	minute := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	s := usesServer(uses, dropped, func() time.Time { return minute })

	held := keyUseTuple{applicationID: "app1", keyID: "key1", method: "GET", route: "r", status: 200, minute: minute}
	s.countKeyUse(held)
	s.countKeyUse(held)
	s.countKeyUse(held)

	s.flushKeyUses(t.Context())
	s.flushKeyUses(t.Context())

	if _, asks := uses.recorded(); asks != 1 || dropped.count() != 2 {
		t.Fatalf("a failed write was asked %d times and reported %d dropped; want once, and the two uses it did "+
			"not record", asks, dropped.count())
	}

	uses.err = nil

	for i := range keyUsesHeld {
		s.countKeyUse(keyUseTuple{applicationID: "app" + strconv.Itoa(i%100), keyID: "key1", route: "r", status: 200,
			minute: minute.Add(time.Duration(i) * time.Minute)})
	}

	s.countKeyUse(keyUseTuple{applicationID: "app1", keyID: "key1", route: "past the bound", status: 200,
		minute: minute})
	s.countKeyUse(keyUseTuple{applicationID: "app0", keyID: "key1", route: "r", status: 200, minute: minute})

	if dropped.count() != 2 {
		t.Fatalf("reported %d dropped before the write; want what was dropped told at the write", dropped.count())
	}

	s.flushKeyUses(t.Context())

	if dropped.count() != 3 {
		t.Fatalf("reported %d dropped; want the new tuple past the bound alone", dropped.count())
	}

	got, _ := uses.recorded()
	if len(got) != keyUsesHeld {
		t.Fatalf("wrote %d tuples, want %d", len(got), keyUsesHeld)
	}

	for _, u := range got {
		if u.ApplicationID == "app0" && u.Minute.Equal(minute) && u.Uses != 2 {
			t.Errorf("a tuple held was counted %d times, want twice", u.Uses)
		}
	}
}

// A KEY'S MINUTE MAKES A BOUNDED NUMBER OF RECORDS, HOWEVER OFTEN ITS USES ARE WRITTEN,
// and keeps its count. Its first keyUsesSourcesAKeyAMinute distinct addresses keep their
// address: by route for its first keyUsesRoutedAKeyAMinute records, then by address and
// status alone, so another address using the key is recorded with its address however
// busy the key's own client was. Past those addresses, or those records, its uses are
// counted without one: by route for keyUsesUnsourcedAKeyAMinute records, then by status
// alone. A tuple already recorded keeps its record, another key keeps its own, and the
// minute's records are forgotten once a minute has passed it.
func TestAKeysMinuteMakesBoundedRecords(t *testing.T) {
	t.Parallel()

	uses, dropped := &memUses{}, &droppedCount{}
	minute := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	now := minute.Add(5 * time.Second)
	s := usesServer(uses, dropped, func() time.Time { return now })

	use := func(key, route, source string, status int) keyUseTuple {
		return keyUseTuple{applicationID: "app1", keyID: key, method: "GET", route: route, status: status,
			source: source, minute: minute}
	}

	const client, thief = "198.51.100.1", "203.0.113.66"

	asked := 0
	count := func(t keyUseTuple) {
		s.countKeyUse(t)
		asked++
	}

	// THE KEY'S CLIENT, BUSY: forty routes from its one address.
	for i := range 40 {
		count(use("key1", "r"+strconv.Itoa(i), client, 200))
	}

	s.flushKeyUses(t.Context())

	// A THIEF'S ADDRESS, NEW TO THE MINUTE, after the client spent every record by route.
	count(use("key1", "r0", thief, 200))
	s.flushKeyUses(t.Context())

	// FRESH ADDRESSES UNTIL THE MINUTE KEEPS NO MORE OF THEM.
	for i := range 35 {
		count(use("key1", "r", "2001:db8::"+strconv.Itoa(i), 200))
	}

	s.flushKeyUses(t.Context())

	// ROUTES FROM NO ADDRESS, PAST THEIR RECORDS, under three statuses.
	for i := range 40 {
		count(use("key1", "u"+strconv.Itoa(i), "", 200))
	}

	count(use("key1", "u-refused", "", http.StatusNotFound))
	count(use("key1", "u-failed", "", http.StatusInternalServerError))

	// THE CLIENT'S FIRST ROUTE AGAIN, which kept its record; AND ANOTHER KEY'S.
	count(use("key1", "r0", client, 200))
	s.countKeyUse(use("key2", "r", "198.51.100.4", 200))
	s.flushKeyUses(t.Context())

	got, _ := uses.recorded()

	records := map[KeyUse]int{}

	var counted int64

	var other []KeyUse

	for _, u := range got {
		if u.KeyID != "key1" {
			other = append(other, u)

			continue
		}

		counted += u.Uses
		u.Uses = 0
		records[u]++
	}

	var routed, bySource, unsourced int

	overflow := map[KeyUse]bool{}

	for u := range records {
		switch {
		case u.Route == RouteOverflow && u.Source != "":
			bySource++
		case u.Route == RouteOverflow:
			overflow[u] = true
		case u.Source != "":
			routed++
		default:
			unsourced++
		}
	}

	if routed != keyUsesRoutedAKeyAMinute || bySource != keyUsesBySourceAKeyAMinute ||
		unsourced != keyUsesUnsourcedAKeyAMinute || counted != int64(asked) || dropped.count() != 0 {
		t.Fatalf("the key's minute made %d records by route with an address, %d by address, %d by route without "+
			"one, counting %d of %d uses, %d dropped", routed, bySource, unsourced, counted, asked, dropped.count())
	}

	// PAST THEM, ONE RECORD A STATUS, by its status alone.
	for _, status := range []int{200, http.StatusNotFound, http.StatusInternalServerError} {
		if r := (KeyUse{ApplicationID: "app1", KeyID: "key1", Method: "OTHER", Route: RouteOverflow, Status: status,
			Minute: minute}); !overflow[r] {
			t.Errorf("no record of the key's uses past its records answered %d: %v", status, overflow)
		}
	}

	if len(overflow) != 3 {
		t.Errorf("the key's minute made %d records by status alone; want three: %v", len(overflow), overflow)
	}

	// THE THIEF'S ADDRESS KEPT, though the client had spent the records by route.
	if r := (KeyUse{ApplicationID: "app1", KeyID: "key1", Method: "OTHER", Route: RouteOverflow, Source: thief,
		Status: 200, Minute: minute}); records[r] != 1 {
		t.Errorf("the thief's use was not recorded with its address: %v", records)
	}

	if r := (KeyUse{ApplicationID: "app1", KeyID: "key1", Method: "GET", Route: "r0", Source: client,
		Status: 200, Minute: minute}); records[r] != 2 {
		t.Errorf("the client's first route was written %d times; want in its first write and again", records[r])
	}

	if len(other) != 1 || other[0].Source != "198.51.100.4" || other[0].Uses != 1 {
		t.Errorf("another key's use was counted %+v; want one record with its address", other)
	}

	// THE MINUTE IS FORGOTTEN ONCE A MINUTE HAS PASSED IT, and the next starts again.
	now = minute.Add(2*time.Minute + 5*time.Second)
	s.countKeyUse(keyUseTuple{applicationID: "app1", keyID: "key1", method: "GET", route: "r", status: 200,
		source: "2001:db8::ffff"})
	s.flushKeyUses(t.Context())

	if got, _ := uses.recorded(); got[len(got)-1].Source != "2001:db8::ffff" ||
		!got[len(got)-1].Minute.Equal(minute.Add(2*time.Minute)) {
		t.Errorf("a later minute's first use was counted %+v; want with its address, in its minute",
			got[len(got)-1])
	}

	s.uses.mu.Lock()
	defer s.uses.mu.Unlock()

	for km := range s.uses.admitted {
		if km.minute.Before(minute.Add(time.Minute)) {
			t.Errorf("a minute past its next is still held: %+v", km)
		}
	}
}

// AN EDGE THAT COUNTS NO KEY'S USES still runs its loop until it is asked to stop, writing
// nothing: it is a background task, and one that returns early is reported as having failed.
func TestAnEdgeWithoutKeyUsesRunsItsLoopUntilAskedToStop(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		for _, s := range []*Server{
			{opts: Options{Now: time.Now, Log: slog.New(slog.DiscardHandler)}},
			{opts: Options{Now: time.Now, Log: slog.New(slog.DiscardHandler),
				Applications: &ApplicationOptions{Store: newMemKeys()}}},
		} {
			ctx, stop := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				s.RecordKeyUses(ctx)
				close(done)
			}()

			time.Sleep(3 * keyUsesFlushEvery)
			synctest.Wait()
			select {
			case <-done:
				t.Fatalf("an edge without key uses returned before it was asked to stop")
			default:
			}

			stop()
			synctest.Wait()
			select {
			case <-done:
			default:
				t.Fatalf("an edge without key uses did not return once asked to stop")
			}
		}
	})
}

// THE USES ARE WRITTEN EVERY FLUSH, EACH WITHIN ITS BUDGET; THE LAST ONCE THE EDGE SERVES
// NOTHING MORE, on a live context of its own however the loop's ended, so what its stop
// drained is in it; and anything counted after that is reported dropped.
func TestKeysUsesAreWrittenEachFlushAndOnceTheEdgeHasStopped(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		uses, dropped := &memUses{}, &droppedCount{}
		s := usesServer(uses, dropped, time.Now)

		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})

		go func() {
			s.RecordKeyUses(ctx)
			close(done)
		}()

		s.countKeyUse(keyUseTuple{applicationID: "app1", keyID: "key1", route: "first", status: 200})

		time.Sleep(keyUsesFlushEvery + time.Second)
		synctest.Wait()

		if got, _ := uses.recorded(); len(got) != 1 || got[0].Route != "first" {
			t.Fatalf("after a flush, wrote %+v", got)
		}

		if want := time.Now().Add(-time.Second).Add(keyUsesBudget); !uses.deadlines[0].Equal(want) {
			t.Errorf("a flush's budget ends %v; want %v", uses.deadlines[0], want)
		}

		stop()
		<-done

		// WHAT A STOP DRAINS IS COUNTED AFTER THE LOOP HAS ENDED.
		s.countKeyUse(keyUseTuple{applicationID: "app1", keyID: "key1", route: "drained", status: 200})

		s.FinishKeyUses(ctx)

		got, asks := uses.recorded()
		if len(got) != 2 || got[1].Route != "drained" || asks != 2 || !uses.live[1] ||
			!uses.deadlines[1].Equal(time.Now().Add(keyUsesBudget)) {
			t.Fatalf("once the edge stopped, wrote %+v in %d writes, the last live %v and due %v", got, asks,
				uses.live, uses.deadlines)
		}

		// USES AFTER THE LAST WRITE ARE REPORTED DROPPED AT ONCE: no write follows them.
		for range 3 {
			s.countKeyUse(keyUseTuple{applicationID: "app1", keyID: "key1", route: "too late", status: 200})
		}

		if got, _ := uses.recorded(); len(got) != 2 || dropped.count() != 3 {
			t.Fatalf("uses after the last write were written %+v and reported %d dropped", got, dropped.count())
		}
	})
}

// keyRequest is a request an application's key made of route, through h.
func keyRequest(t *testing.T, route string) *http.Request {
	t.Helper()

	g := webauth.NewApplicationGrant(t.Context(), webauth.Principal{Kind: webauth.KindApplication,
		Issuer: webauth.IssuerApplication, ApplicationID: "app1", KeyID: "key1"}, nil, time.Time{})

	r := httptest.NewRequestWithContext(webauth.WithGrant(t.Context(), g), http.MethodGet, route, http.NoBody)
	r.Pattern = "GET " + route

	return r
}

// THE LAST WRITE WAITS FOR WHAT IS STILL BEING ANSWERED, within its budget, and no longer
// than it is: a request in flight when the edge stops (a stream its stop closed ends
// inside its handler, before it is counted) is in the last write, made as soon as the
// last of them is counted; one still running past the budget is reported dropped once it
// ends, with no write to come.
func TestTheLastWriteWaitsForWhatIsBeingAnswered(t *testing.T) {
	t.Parallel()

	for name, slow := range map[string]bool{"every request ends": false, "one runs past the budget": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				uses, dropped := &memUses{}, &droppedCount{}
				s := usesServer(uses, dropped, time.Now)

				release := map[string]chan struct{}{"/quick": make(chan struct{}), "/slow": make(chan struct{})}
				h := s.keyUsesInFlight(s.countKeyUses(http.HandlerFunc(func(w http.ResponseWriter,
					r *http.Request,
				) {
					<-release[r.URL.Path]
					w.WriteHeader(http.StatusOK)
				})))

				served := make(chan struct{}, 2)

				for _, route := range []string{"/quick", "/slow"} {
					go func() {
						h.ServeHTTP(httptest.NewRecorder(), keyRequest(t, route))
						served <- struct{}{}
					}()
				}

				synctest.Wait()

				start := time.Now()
				finished := make(chan struct{})

				go func() {
					s.FinishKeyUses(t.Context())
					close(finished)
				}()

				synctest.Wait()

				select {
				case <-finished:
					t.Fatal("the last write was made with requests still being answered")
				default:
				}

				// THE QUICK ONE ENDS A SECOND IN; THE SLOW ONE AT ONCE AFTER, or never within the
				// budget.
				time.Sleep(time.Second)
				close(release["/quick"])
				<-served

				if !slow {
					close(release["/slow"])
					<-served
				}

				<-finished

				waited := time.Since(start)
				got, _ := uses.recorded()

				switch {
				case !slow && (waited != time.Second || len(got) != 2 || dropped.count() != 0 ||
					!uses.deadlines[0].Equal(start.Add(time.Second+keyUsesBudget))):
					t.Fatalf("the last write waited %v and wrote %+v, %d dropped, due %v; want made the moment the "+
						"last request was counted, with both", waited, got, dropped.count(), uses.deadlines)
				case slow && (waited != keyUsesBudget || len(got) != 1 || got[0].Route != "GET /quick" ||
					dropped.count() != 0):
					t.Fatalf("the last write waited %v and wrote %+v, %d dropped; want the budget, with the quick "+
						"request's use alone", waited, got, dropped.count())
				}

				if slow {
					close(release["/slow"])
					<-served

					if dropped.count() != 1 {
						t.Fatalf("a use ended past the last write was reported %d dropped; want one", dropped.count())
					}
				}
			})
		})
	}
}

// A USE IS COUNTED HOWEVER ITS HANDLER ENDS: one that panicked, having written nothing,
// as a 500, and the panic goes on.
func TestAUseIsCountedWhenItsHandlerPanics(t *testing.T) {
	t.Parallel()

	uses, dropped := &memUses{}, &droppedCount{}
	s := usesServer(uses, dropped, time.Now)

	h := s.keyUsesInFlight(s.countKeyUses(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	})))

	func() {
		defer func() {
			if p := recover(); p != http.ErrAbortHandler { //nolint:errorlint // the very value panicked with
				t.Errorf("the handler's panic went on as %v", p)
			}
		}()

		h.ServeHTTP(httptest.NewRecorder(), keyRequest(t, "/panics"))
	}()

	s.flushKeyUses(t.Context())

	if got, _ := uses.recorded(); len(got) != 1 || got[0].Status != http.StatusInternalServerError ||
		got[0].Route != "GET /panics" {
		t.Fatalf("a panicking handler's use was counted %+v; want one, a 500", got)
	}

	s.uses.mu.Lock()
	defer s.uses.mu.Unlock()

	if s.uses.inflight != 0 {
		t.Fatalf("a panicking handler's request is still in flight: %d", s.uses.inflight)
	}
}

// A WRITE THE LOOP HAS BEGUN IS NOT CANCELLED BY ITS STOP: its uses were taken to be
// written, and a cancelled write would report them dropped.
func TestAWriteBegunOutlivesTheLoopsStop(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		writing, release := make(chan struct{}), make(chan struct{})
		uses := &blockingUses{writing: writing, release: release}
		dropped := &droppedCount{}

		s := &Server{opts: Options{Now: time.Now, Log: slog.New(slog.DiscardHandler),
			Applications: &ApplicationOptions{Store: newMemKeys(), Uses: uses, Observer: dropped}}}

		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})

		go func() {
			s.RecordKeyUses(ctx)
			close(done)
		}()

		s.countKeyUse(keyUseTuple{applicationID: "app1", keyID: "key1", route: "r", status: 200})

		time.Sleep(keyUsesFlushEvery)
		<-writing

		stop()
		synctest.Wait()
		close(release)
		<-done

		if uses.err != nil || dropped.count() != 0 {
			t.Fatalf("a write begun before the stop ended %v, %d dropped", uses.err, dropped.count())
		}
	})
}

// blockingUses is a store whose write waits to be released, and keeps its context's
// error as the write ends.
type blockingUses struct {
	writing, release chan struct{}
	err              error
}

func (b *blockingUses) RecordKeyUses(ctx context.Context, uses []KeyUse) (int64, error) {
	close(b.writing)
	<-b.release

	if b.err = ctx.Err(); b.err != nil {
		return 0, b.err
	}

	var n int64
	for _, u := range uses {
		n += u.Uses
	}

	return n, nil
}

// WHAT THE EXPORT WAITS FOR IS AT LEAST WHAT A MINUTE'S COUNTS TAKE TO BE WRITTEN: the
// minute itself, a write's period and its budget.
func TestTheAuditSettlesAfterTheLastWriteOfAMinute(t *testing.T) {
	t.Parallel()

	if worst := time.Minute + keyUsesFlushEvery + keyUsesBudget; worst > application.AuditSettle {
		t.Fatalf("a minute's counts may be written %s after it began, past the export's %s", worst,
			application.AuditSettle)
	}
}

// AN ADDRESS AMONG A MINUTE'S FIRST KEEPS ITS ADDRESS WHATEVER OTHERS SPENT: after the
// key's records by route are spent, and its records by address too, by addresses answered
// several statuses each, a new address is still recorded with its address; and a use
// dropped past what is held takes no place in its minute.
func TestANewAddressKeepsItsPlaceWhateverOthersSpent(t *testing.T) {
	t.Parallel()

	uses, dropped := &memUses{}, &droppedCount{}
	minute := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	s := usesServer(uses, dropped, func() time.Time { return minute })

	use := func(route, source string, status int) keyUseTuple {
		return keyUseTuple{applicationID: "app1", keyID: "key1", method: "GET", route: route, status: status,
			source: source, minute: minute}
	}

	// THE RECORDS BY ROUTE, spent by the client.
	for i := range keyUsesRoutedAKeyAMinute {
		s.countKeyUse(use("r"+strconv.Itoa(i), "198.51.100.1", 200))
	}

	// THE RECORDS BY ADDRESS, spent by sixteen workers answered two statuses each.
	for i := range keyUsesBySourceAKeyAMinute / 2 {
		for _, status := range []int{200, http.StatusNotFound} {
			s.countKeyUse(use("w", "2001:db8::"+strconv.Itoa(i), status))
		}
	}

	const late = "203.0.113.66"

	s.countKeyUse(use("r0", late, 200))
	s.flushKeyUses(t.Context())

	got, _ := uses.recorded()

	found := false

	for _, u := range got {
		if u.Source == late {
			found = u.Route == RouteOverflow && u.Method == "OTHER" && u.Status == 200 && u.Uses == 1
		}
	}

	if !found {
		t.Fatalf("a new address after the others spent the records was not recorded with its address: %+v", got)
	}

	// AN ADDRESS THAT HAS ITS RECORD, ANSWERED ANOTHER STATUS once the records by address are
	// spent, is counted without its address: the exemption is one record an address.
	s.countKeyUse(use("w", "2001:db8::0", http.StatusInternalServerError))
	s.flushKeyUses(t.Context())

	got, _ = uses.recorded()

	if last := got[len(got)-1]; last.Source != "" || last.Route != "w" || last.Status != http.StatusInternalServerError {
		t.Fatalf("an address with its record, past the records by address, was counted %+v; want without it", last)
	}

	// A USE DROPPED PAST WHAT IS HELD TAKES NO PLACE IN ITS MINUTE.
	s.uses.mu.Lock()
	s.uses.held = map[keyUseTuple]int64{}

	for i := range keyUsesHeld {
		s.uses.held[keyUseTuple{applicationID: "filler", keyID: "k", route: strconv.Itoa(i), status: 200}] = 1
	}
	s.uses.mu.Unlock()

	s.countKeyUse(use("never held", "198.51.100.200", 200))

	s.uses.mu.Lock()
	defer s.uses.mu.Unlock()

	a := s.uses.admitted[keyMinute{applicationID: "app1", keyID: "key1", minute: minute}]
	if a.sources["198.51.100.200"] || a.tuples[use("never held", "198.51.100.200", 200)] {
		t.Fatalf("a use dropped past what is held took a place in its minute: %+v", a)
	}
}

// A USE'S MINUTE IS NEVER BEFORE THE LATEST STAMPED: a clock stepped back counts it in the
// latest minute, so a minute already forgotten never makes records again.
func TestAUsesMinuteNeverStepsBack(t *testing.T) {
	t.Parallel()

	uses, dropped := &memUses{}, &droppedCount{}
	minute := time.Date(2026, 12, 5, 12, 5, 0, 0, time.UTC)
	now := minute.Add(10 * time.Second)
	s := usesServer(uses, dropped, func() time.Time { return now })

	s.countKeyUse(keyUseTuple{applicationID: "app1", keyID: "key1", method: "GET", route: "r", status: 200})

	now = minute.Add(-3 * time.Minute)
	s.countKeyUse(keyUseTuple{applicationID: "app1", keyID: "key1", method: "GET", route: "r", status: 200})
	s.flushKeyUses(t.Context())

	if got, _ := uses.recorded(); len(got) != 1 || !got[0].Minute.Equal(minute) || got[0].Uses != 2 {
		t.Fatalf("a use stamped as the clock stepped back was counted %+v; want in the latest minute", got)
	}
}

// WHAT IS IN FLIGHT IS WRAPPED OUTSIDE AUTHENTICATION, on the API and on a session's CDP
// alike, and the counting inside it: a request being authenticated is one the last write
// waits for. Read from the source, as the mounts are what nothing else can observe.
func TestKeysUsesAreInFlightFromBeforeAuthentication(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("edge.go")
	if err != nil {
		t.Fatal(err)
	}

	for _, mount := range []string{
		`return s.keyUsesInFlight(s.authenticated(s.countKeyUses(s.keepingViewer(s.opts.API)), resourceAPI))`,
		`return s.keyUsesInFlight(s.cdpGate(s.authenticated(s.countKeyUses(http.HandlerFunc(s.cdp)), resourceAPI)))`,
	} {
		if !strings.Contains(string(src), mount) {
			t.Errorf("edge.go does not mount %s", mount)
		}
	}
}
