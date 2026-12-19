package edge

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

// activity is what the edge has served, for a browser deployment's idle stop (#2256): how many
// requests are in flight, a WebSocket among them for as long as it is open, and when the last
// one ended. The health route is not counted: a monitor polling it would otherwise keep its
// host awake for ever.
//
// THE NEWEST END, KEPT AS THE CLOCK GAVE IT: a time.Time keeps the clock's monotonic reading,
// which a wall clock set forward does not move, and of two ends the later is kept whichever is
// recorded last.
type activity struct {
	mu       sync.Mutex
	inFlight int
	last     time.Time
}

// counted wraps next so every request but the health route is counted while it runs.
func (s *Server) counted(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// THE CONTROL PLANE'S HEALTH ROUTE ALONE, by GET or HEAD, which its route serves both: a
		// request to it on a preview's host is the preview's, and counted.
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/healthz" && !s.forPreview(r) {
			next.ServeHTTP(w, r)

			return
		}

		s.activity.mu.Lock()
		s.activity.inFlight++
		s.activity.mu.Unlock()

		defer func() {
			ended := s.opts.Now()

			s.activity.mu.Lock()
			defer s.activity.mu.Unlock()

			s.activity.inFlight--
			if ended.After(s.activity.last) {
				s.activity.last = ended
			}
		}()

		next.ServeHTTP(w, r)
	})
}

// Activity answers how many requests the edge is serving and when the last one ended, zero
// for none since it began.
func (s *Server) Activity() (int, time.Time) {
	s.activity.mu.Lock()
	defer s.activity.mu.Unlock()

	return s.activity.inFlight, s.activity.last
}

// forPreview answers whether r is for a preview, by its host or its connection's SNI, as
// routePreview decides.
func (s *Server) forPreview(r *http.Request) bool {
	if !s.previewsOn() {
		return false
	}

	if s.underPreviewDomain(hostOf(r)) {
		return true
	}

	if r.TLS == nil {
		return false
	}

	sni := strings.ToLower(strings.TrimSuffix(r.TLS.ServerName, "."))

	return sni != "" && s.underPreviewDomain(sni)
}
