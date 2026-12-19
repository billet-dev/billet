package edge

import (
	"net/http"
	"sync/atomic"
	"time"
)

// activity is what the edge has served, for a browser deployment's idle stop (#2256): how many
// requests are in flight, a WebSocket among them for as long as it is open, and when the last
// one ended. The health route is not counted: a monitor polling it would otherwise keep its
// host awake for ever.
type activity struct {
	inFlight atomic.Int64
	// last is when the last counted request ended, in Unix nanoseconds, 0 for none.
	last atomic.Int64
}

// counted wraps next so every request but the health route is counted while it runs.
func (s *Server) counted(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)

			return
		}

		s.activity.inFlight.Add(1)

		defer func() {
			s.activity.last.Store(s.opts.Now().UnixNano())
			s.activity.inFlight.Add(-1)
		}()

		next.ServeHTTP(w, r)
	})
}

// Activity answers how many requests the edge is serving and when the last one ended, zero
// for none since it began.
func (s *Server) Activity() (int, time.Time) {
	n := int(s.activity.inFlight.Load())

	last := s.activity.last.Load()
	if last == 0 {
		return n, time.Time{}
	}

	return n, time.Unix(0, last)
}
