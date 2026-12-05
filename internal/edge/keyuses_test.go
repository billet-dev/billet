package edge

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/webauth"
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

func newUsesRig(t *testing.T, now func() time.Time) *usesRig {
	t.Helper()

	r := &keyRig{rig: newRig(t, now), keys: newMemKeys()}
	ur := &usesRig{keyRig: r, uses: &memUses{}, dropped: &droppedCount{}}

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

	minute := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	ur := newUsesRig(t, func() time.Time { return minute.Add(30 * time.Second) })

	for range 3 {
		if rec := ur.do(http.MethodGet, "/api/v1/audit?since=2026-12-01T00:00:00Z", bearer(appKey)); rec.Code !=
			http.StatusNotImplemented {
			t.Fatalf("the audit with none offered: %d %s", rec.Code, rec.Body)
		}
	}

	ur.do(http.MethodPost, "/api/v1/nothing/guest-said-this", bearer(appKey))
	ur.do("PROPFIND", "/api/v1/audit", bearer(appKey))
	ur.do(http.MethodConnect, "/api/v1/audit", bearer(appKey))

	// A PERSON'S, NO KEY'S, though it reaches the API through what counts a key's.
	if rec := ur.do(http.MethodGet, "/api/v1/audit", ur.signIn().send); rec.Code != http.StatusNotImplemented {
		t.Fatalf("a person's request was answered %d %s; want the API's own", rec.Code, rec.Body)
	}

	ur.srv.flushKeyUses(t.Context())

	got, _ := ur.uses.recorded()
	if len(got) != 4 {
		t.Fatalf("recorded %+v; want four tuples", got)
	}

	use := func(method, route string, status int, n int64) KeyUse {
		return KeyUse{ApplicationID: appID, KeyID: keyID, Method: method, Route: route, Source: "192.0.2.1",
			Status: status, Minute: minute, Uses: n}
	}

	want := map[string]KeyUse{
		"GET":                     use("GET", "GET /api/v1/audit", http.StatusNotImplemented, 3),
		"POST":                    use("POST", "/", http.StatusNotFound, 1),
		"OTHER /":                 use("OTHER", "/", http.StatusNotFound, 1),
		"OTHER " + RouteUnmatched: use("OTHER", RouteUnmatched, 0, 1),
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

		// A CONNECT'S STATUS IS WHATEVER THE ROUTER ANSWERED IT, which this does not judge.
		if key == "OTHER "+RouteUnmatched {
			w.Status = u.Status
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
// and keeps its count: its first keyUsesSourcedAKeyAMinute tuples keep their source, the
// next keyUsesFoldedAKeyAMinute are counted without one, and the rest by their status
// alone, across every write of the minute. A tuple already recorded keeps its own, another
// key of the same application keeps its sources, and the next minute starts again.
func TestAKeysMinuteMakesBoundedRecords(t *testing.T) {
	t.Parallel()

	uses, dropped := &memUses{}, &droppedCount{}
	minute := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	now := minute.Add(5 * time.Second)
	s := usesServer(uses, dropped, func() time.Time { return now })

	busy := func(key, route, source string, at time.Time) keyUseTuple {
		return keyUseTuple{applicationID: "app1", keyID: key, method: "GET", route: route, status: 200,
			source: source, minute: at}
	}

	// FROM FRESH ADDRESSES OVER SIX WRITES OF ONE MINUTE, then of many routes from none.
	asked := 0

	for write := range 6 {
		for i := range 50 {
			s.countKeyUse(busy("key1", "r", "2001:db8::"+strconv.Itoa(write)+":"+strconv.Itoa(i), minute))
			asked++
		}

		for i := range 20 {
			s.countKeyUse(busy("key1", "r"+strconv.Itoa(write*20+i), "", minute))
			asked++
		}

		s.flushKeyUses(t.Context())
	}

	// ITS FIRST SOURCE AGAIN, which kept its record; AND ANOTHER KEY'S, which keeps its own.
	s.countKeyUse(busy("key1", "r", "2001:db8::0:0", minute))
	s.countKeyUse(busy("key2", "r", "198.51.100.4", minute))
	asked++

	s.flushKeyUses(t.Context())

	got, _ := uses.recorded()

	records := map[KeyUse]int64{}

	var counted int64

	for _, u := range got {
		if u.KeyID != "key1" {
			continue
		}

		counted += u.Uses
		u.Uses = 0
		records[u]++
	}

	var sourced, folded, overflow int

	for u := range records {
		switch {
		case u.Route == RouteOverflow:
			overflow++
		case u.Source == "":
			folded++
		default:
			sourced++
		}
	}

	if sourced != keyUsesSourcedAKeyAMinute || folded != keyUsesFoldedAKeyAMinute || overflow != 1 ||
		counted != int64(asked) || dropped.count() != 0 {
		t.Fatalf("the key's minute made %d records with a source, %d without and %d past them, counting %d of %d "+
			"uses, %d dropped", sourced, folded, overflow, counted, asked, dropped.count())
	}

	if r := (KeyUse{ApplicationID: "app1", KeyID: "key1", Method: "GET", Route: "r", Source: "2001:db8::0:0",
		Status: 200, Minute: minute}); records[r] != 2 {
		t.Errorf("the first source's tuple was written %d times; want in its first write and again", records[r])
	}

	for _, u := range got {
		if u.KeyID == "key2" && u.Source != "198.51.100.4" {
			t.Errorf("another key's use was counted %+v; want with its source", u)
		}
	}

	// THE NEXT MINUTE STARTS AGAIN, its key's records forgotten once the minute is past.
	now = minute.Add(time.Minute + 5*time.Second)
	s.countKeyUse(busy("key1", "r", "2001:db8::ffff", minute.Add(time.Minute)))
	s.flushKeyUses(t.Context())

	if got, _ := uses.recorded(); got[len(got)-1].Source != "2001:db8::ffff" {
		t.Errorf("the next minute's first use was counted %+v; want with its source", got[len(got)-1])
	}

	s.uses.mu.Lock()
	defer s.uses.mu.Unlock()

	for km := range s.uses.admitted {
		if km.minute.Before(minute.Add(time.Minute)) {
			t.Errorf("a past minute's records are still held: %+v", km)
		}
	}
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

		// A USE AFTER THE LAST WRITE IS REPORTED DROPPED AT ONCE: no write follows it.
		s.countKeyUse(keyUseTuple{applicationID: "app1", keyID: "key1", route: "too late", status: 200})

		if got, _ := uses.recorded(); len(got) != 2 || dropped.count() != 1 {
			t.Fatalf("a use after the last write was written %+v and reported %d dropped", got, dropped.count())
		}
	})
}

// THE LAST WRITE WAITS FOR WHAT IS STILL BEING ANSWERED, within its budget: a request in
// flight when the edge stops (a stream its stop closed ends inside its handler, before it
// is counted) is in the last write; one still running past the budget is reported
// dropped once it ends, with no write to come.
func TestTheLastWriteWaitsForWhatIsBeingAnswered(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		uses, dropped := &memUses{}, &droppedCount{}
		s := usesServer(uses, dropped, time.Now)

		release := map[string]chan struct{}{"quick": make(chan struct{}), "slow": make(chan struct{})}
		h := s.countKeyUses(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-release[r.URL.Path[1:]]
			w.WriteHeader(http.StatusOK)
		}))

		g := webauth.NewApplicationGrant(t.Context(), webauth.Principal{Kind: webauth.KindApplication,
			Issuer: webauth.IssuerApplication, ApplicationID: "app1", KeyID: "key1"}, nil, time.Time{})

		served := make(chan struct{}, 2)

		for _, path := range []string{"/quick", "/slow"} {
			r := httptest.NewRequestWithContext(webauth.WithGrant(t.Context(), g), http.MethodGet, path, http.NoBody)
			r.Pattern = "GET " + path

			go func() {
				h.ServeHTTP(httptest.NewRecorder(), r)
				served <- struct{}{}
			}()
		}

		synctest.Wait()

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

		// THE QUICK ONE ENDS WITHIN THE BUDGET; THE SLOW ONE DOES NOT.
		close(release["quick"])
		<-served

		<-finished

		got, _ := uses.recorded()
		if len(got) != 1 || got[0].Route != "GET /quick" || dropped.count() != 0 {
			t.Fatalf("the last write wrote %+v, %d dropped; want the quick request's use alone", got, dropped.count())
		}

		close(release["slow"])
		<-served

		if dropped.count() != 1 {
			t.Fatalf("a use ended past the last write was reported %d dropped; want one", dropped.count())
		}
	})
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
