package edge

import (
	"net/http"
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
		if r.Method == http.MethodGet && r.URL.Path == "/healthz" {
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
