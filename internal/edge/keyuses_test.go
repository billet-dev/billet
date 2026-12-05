package edge

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/webauth"
)

// memUses records the keys' uses written, or answers err.
type memUses struct {
	mu   sync.Mutex
	got  []KeyUse
	err  error
	asks int
}

func (m *memUses) RecordKeyUses(_ context.Context, uses []KeyUse) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.asks++
	if m.err != nil {
		return m.err
	}

	m.got = append(m.got, uses...)

	return nil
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

// asKey is r as an application's key would make it, from source.
func asKey(t *testing.T, r *http.Request, source string) *http.Request {
	t.Helper()

	g := webauth.NewApplicationGrant(t.Context(), webauth.Principal{Kind: webauth.KindApplication,
		Issuer: webauth.IssuerApplication, ApplicationID: "app1", KeyID: "key1"}, nil, time.Time{})

	return r.WithContext(application.WithSource(webauth.WithGrant(r.Context(), g), source))
}

// A KEY'S USES ARE COUNTED BY THE ROUTE'S PATTERN, ITS METHOD, ITS STATUS AND ITS SOURCE,
// never the path it asked, which may carry anything; one of no route is "unmatched"; and
// a person's requests are no key's use.
func TestAKeysUsesAreCountedByTheRoutesPattern(t *testing.T) {
	t.Parallel()

	uses, dropped := &memUses{}, &droppedCount{}
	minute := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	s := usesServer(uses, dropped, func() time.Time { return minute.Add(30 * time.Second) })

	api := http.NewServeMux()
	api.HandleFunc("GET /api/v1/things/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	h := s.countKeyUses(api)

	for range 3 {
		h.ServeHTTP(httptest.NewRecorder(), asKey(t, httptest.NewRequest(http.MethodGet,
			"/api/v1/things/guest-said-this", nil), "203.0.113.7"))
	}

	h.ServeHTTP(httptest.NewRecorder(), asKey(t, httptest.NewRequest(http.MethodPost,
		"/api/v1/nothing/guest-said-this", nil), "203.0.113.7"))

	// A PERSON'S, NO KEY'S.
	person := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Subject: "octocat"},
		webauth.NewScope([]string{"acme"}, nil), time.Time{})
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/things/1", nil).WithContext(
		webauth.WithGrant(t.Context(), person)))

	s.flushKeyUses(t.Context())

	got, _ := uses.recorded()
	if len(got) != 2 {
		t.Fatalf("recorded %+v", got)
	}

	want := map[string]KeyUse{
		"GET /api/v1/things/{id}": {ApplicationID: "app1", KeyID: "key1", Method: "GET",
			Route: "GET /api/v1/things/{id}", Source: "203.0.113.7", Status: 204, Minute: minute, Uses: 3},
		RouteUnmatched: {ApplicationID: "app1", KeyID: "key1", Method: "POST", Route: RouteUnmatched,
			Source: "203.0.113.7", Status: 404, Minute: minute, Uses: 1},
	}

	for _, u := range got {
		if u != want[u.Route] {
			t.Errorf("recorded %+v, want %+v", u, want[u.Route])
		}
	}

	if dropped.count() != 0 {
		t.Errorf("reported %d dropped", dropped.count())
	}
}

// A WRITE THAT FAILS IS REPORTED DROPPED, NEVER WRITTEN AGAIN; a new tuple past what is
// held between writes is dropped and reported, while one already held is still counted.
func TestKeysUsesTheEdgeCannotRecordAreReportedDropped(t *testing.T) {
	t.Parallel()

	uses, dropped := &memUses{err: errors.New("the ledger did not answer")}, &droppedCount{}
	minute := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	s := usesServer(uses, dropped, func() time.Time { return minute })

	held := keyUseTuple{applicationID: "app1", keyID: "key1", method: "GET", route: "r", status: 200, minute: minute}
	s.countKeyUse(held)
	s.countKeyUse(held)

	s.flushKeyUses(t.Context())
	s.flushKeyUses(t.Context())

	if _, asks := uses.recorded(); asks != 1 || dropped.count() != 2 {
		t.Fatalf("a failed write was asked %d times and reported %d dropped; want once, and both uses",
			asks, dropped.count())
	}

	uses.err = nil

	for i := range keyUsesHeld {
		s.countKeyUse(keyUseTuple{applicationID: "app1", keyID: "key1", route: "r", status: 200,
			minute: minute.Add(time.Duration(i) * time.Minute)})
	}

	s.countKeyUse(keyUseTuple{applicationID: "app1", keyID: "key1", route: "past the bound", status: 200,
		minute: minute})
	s.countKeyUse(keyUseTuple{applicationID: "app1", keyID: "key1", route: "r", status: 200, minute: minute})

	if dropped.count() != 3 {
		t.Fatalf("reported %d dropped; want the new tuple past the bound alone", dropped.count())
	}

	s.flushKeyUses(t.Context())

	got, _ := uses.recorded()
	if len(got) != keyUsesHeld {
		t.Fatalf("wrote %d tuples, want %d", len(got), keyUsesHeld)
	}

	for _, u := range got {
		if u.Minute.Equal(minute) && u.Uses != 2 {
			t.Errorf("a tuple held was counted %d times, want twice", u.Uses)
		}
	}
}

// THE USES ARE WRITTEN EVERY FLUSH, AND WHAT WAS COUNTED LAST AS THE EDGE STOPS: the loop
// returns once it has.
func TestKeysUsesAreWrittenEachFlushAndAsTheEdgeStops(t *testing.T) {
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

		s.countKeyUse(keyUseTuple{applicationID: "app1", keyID: "key1", route: "last", status: 200})
		stop()
		<-done

		if got, _ := uses.recorded(); len(got) != 2 || got[1].Route != "last" {
			t.Fatalf("as the edge stopped, wrote %+v", got)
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
