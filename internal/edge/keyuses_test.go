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

	// A PERSON'S, NO KEY'S.
	ur.do(http.MethodGet, "/api/v1/audit", func(r *http.Request) { r.Header.Set("Authorization", "Bearer x.y.z") })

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
		"GET":   use("GET", "GET /api/v1/audit", http.StatusNotImplemented, 3),
		"POST":  use("POST", "/", http.StatusNotFound, 1),
		"OTHER": use("OTHER", "/", http.StatusNotFound, 1),
	}

	for _, u := range got {
		if u != want[u.Method] {
			t.Errorf("recorded %+v, want %+v", u, want[u.Method])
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

// ONE APPLICATION ASKING FROM MANY ADDRESSES KEEPS ITS COUNT AND TAKES NO ROOM FROM
// ANOTHER'S: past its bound of tuples with their source, its new ones are counted without
// it, and another application's are still held with theirs.
func TestOneApplicationsSourcesCrowdOutNoOther(t *testing.T) {
	t.Parallel()

	uses, dropped := &memUses{}, &droppedCount{}
	minute := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	s := usesServer(uses, dropped, func() time.Time { return minute })

	busy := func(source string) keyUseTuple {
		return keyUseTuple{applicationID: "busy", keyID: "key1", method: "GET", route: "r", status: 200,
			source: source, minute: minute}
	}

	for i := range keyUsesHeld {
		s.countKeyUse(busy("2001:db8::" + strconv.FormatInt(int64(i), 16)))
	}

	quiet := keyUseTuple{applicationID: "quiet", keyID: "key2", method: "GET", route: "r", status: 200,
		source: "198.51.100.4", minute: minute}
	s.countKeyUse(quiet)

	s.flushKeyUses(t.Context())

	got, _ := uses.recorded()

	var sourced, folded, quietUses int64

	for _, u := range got {
		switch {
		case u.ApplicationID == "quiet" && u.Source == quiet.source:
			quietUses += u.Uses
		case u.ApplicationID == "busy" && u.Source == "":
			folded += u.Uses
		case u.ApplicationID == "busy":
			sourced++
		}
	}

	if sourced != keyUsesHeldAnApplication || folded != keyUsesHeld-keyUsesHeldAnApplication || quietUses != 1 ||
		dropped.count() != 0 {
		t.Errorf("held %d of the busy application's tuples with their source and %d uses without; the quiet one's "+
			"%d; %d dropped", sourced, folded, quietUses, dropped.count())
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

		s.countKeyUse(keyUseTuple{applicationID: "app1", keyID: "key1", route: "too late", status: 200})
		s.flushKeyUses(t.Context())

		if got, _ := uses.recorded(); len(got) != 2 || dropped.count() != 1 {
			t.Fatalf("a use after the last write was written %+v and reported %d dropped", got, dropped.count())
		}
	})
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
