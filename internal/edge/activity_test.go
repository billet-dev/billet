package edge

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/api"
)

func activityEdge(t *testing.T, now func() time.Time) *Server {
	t.Helper()

	theAPI, err := api.New(nil, nil, nil, nil, time.Now)
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}

	srv, err := New(t.Context(), Options{Origin: "http://127.0.0.1:8411", Lifetime: 12 * time.Hour,
		Recheck: 5 * time.Minute, Store: newMemStore(time.Now), API: theAPI, Schema: []byte(`{}`), Now: now,
		Log: slog.New(slog.DiscardHandler), Applications: &ApplicationOptions{Store: newMemKeys()},
		ApplicationsOnly: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return srv
}

// THE EDGE COUNTS WHAT IT SERVES, BUT ITS HEALTH ROUTE (#2256): a health check leaves its
// activity untouched, so a monitor never keeps an idle host awake, and any other request,
// answered or refused, is when it last served.
func TestTheEdgeCountsWhatItServesButItsHealth(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	srv := activityEdge(t, func() time.Time { return at })
	h := srv.Handler()

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), method, "/healthz", http.NoBody))

		if n, last := srv.Activity(); n != 0 || !last.IsZero() {
			t.Fatalf("after a %s health check the edge reads %d in flight, last %v; want nothing served", method, n, last)
		}
	}

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/nothing-here", http.NoBody))

	if n, last := srv.Activity(); n != 0 || !last.Equal(at) {
		t.Errorf("after a request the edge reads %d in flight, last %v; want none in flight, last %v", n, last, at)
	}
}

// A REQUEST IS IN FLIGHT UNTIL IT IS ANSWERED, and its end is the last served.
func TestARequestIsInFlightUntilAnswered(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	srv := activityEdge(t, func() time.Time { return at })

	entered, release := make(chan struct{}), make(chan struct{})
	h := srv.counted(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release
	}))

	done := make(chan struct{})

	go func() {
		defer close(done)
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/browser/sessions", http.NoBody))
	}()

	<-entered

	if n, last := srv.Activity(); n != 1 || !last.IsZero() {
		t.Errorf("while a request runs the edge reads %d in flight, last %v; want one, none ended", n, last)
	}

	close(release)
	<-done

	if n, last := srv.Activity(); n != 0 || !last.Equal(at) {
		t.Errorf("once it ended the edge reads %d in flight, last %v; want none, %v", n, last, at)
	}
}

// THE NEWEST END IS KEPT, whichever is recorded last: a request that ended earlier, recorded
// after one that ended later, leaves the later end standing.
func TestTheNewestEndIsKept(t *testing.T) {
	t.Parallel()

	later := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	ends := []time.Time{later, later.Add(-time.Hour)}
	srv := activityEdge(t, func() time.Time {
		at := ends[0]
		ends = ends[1:]

		return at
	})

	h := srv.counted(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	for range 2 {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", http.NoBody))
	}

	if _, last := srv.Activity(); !last.Equal(later) {
		t.Errorf("after an end at %v and an earlier one recorded after it, the last reads %v", later, last)
	}
}

// A PREVIEW'S HEALTH ROUTE IS THE PREVIEW'S, and counted: only the control plane's own health
// check is left out.
func TestAPreviewsHealthRouteIsCounted(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	srv := &Server{opts: Options{Now: func() time.Time { return at }, Previews: &PreviewOptions{Domain: "previews.test"}}}
	h := srv.counted(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	own := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://billet.test/healthz", http.NoBody)
	h.ServeHTTP(httptest.NewRecorder(), own)

	if _, last := srv.Activity(); !last.IsZero() {
		t.Fatalf("the control plane's health check was counted, last %v", last)
	}

	preview := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://p-1.previews.test/healthz",
		http.NoBody)
	h.ServeHTTP(httptest.NewRecorder(), preview)

	if _, last := srv.Activity(); !last.Equal(at) {
		t.Errorf("a preview's /healthz was not counted: last %v", last)
	}
}
