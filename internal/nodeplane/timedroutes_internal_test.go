package nodeplane

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"
)

type toldRoutes struct {
	mu     sync.Mutex
	routes []string
}

func (r *toldRoutes) RouteServed(route string, _ time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.routes = append(r.routes, route)
}

// THE ROUTER TELLS A REDIRECT BY ITS PATTERN: its redirect to a subtree's slash sets
// Pattern to the pattern it matched, never the request's path, so no label carries what a
// caller named (measured on Go 1.26, 2026-12-08); a request no route matched is told as
// "unmatched". A Go that set the path would fail here before a node's name became a label.
func TestTheRouterTellsARedirectByItsPattern(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/nodes/{node}/poll", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /v1/tree/", func(http.ResponseWriter, *http.Request) {})

	told := &toldRoutes{}
	handler := timedRoutes(mux, told)

	for path, status := range map[string]int{
		"/v1/nodes/n1/poll": http.StatusOK,
		"/v1/tree":          http.StatusTemporaryRedirect,
		"/v1/nowhere":       http.StatusNotFound,
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody))

		if rec.Code != status {
			t.Errorf("GET %s answered %d, want %d", path, rec.Code, status)
		}
	}

	told.mu.Lock()
	defer told.mu.Unlock()

	slices.Sort(told.routes)
	if want := []string{"GET /v1/nodes/{node}/poll", "GET /v1/tree/", "unmatched"}; !slices.Equal(told.routes, want) {
		t.Errorf("told %v, want %v", told.routes, want)
	}
}
