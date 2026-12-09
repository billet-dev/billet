package app

import (
	"sync/atomic"
	"time"

	"github.com/junioryono/billet/internal/metrics"
	"github.com/junioryono/billet/internal/nodeplane"
)

// The node wire's route times report through nodeplane.RouteObserver, which the plane
// declares and internal/metrics satisfies without either importing the other.
var _ nodeplane.RouteObserver = (*metrics.WireObserver)(nil)

// wireRoutes joins the node wire to the metrics endpoint, which may start serving
// before or after the wire does: the wire is handed this from its start, and the
// endpoint, once it serves, what this tells. Until then it tells nothing.
type wireRoutes struct {
	observer atomic.Pointer[nodeplane.RouteObserver]
}

// observe sets what these times tell.
func (w *wireRoutes) observe(o nodeplane.RouteObserver) { w.observer.Store(&o) }

// RouteServed tells one request, when anything is told.
func (w *wireRoutes) RouteServed(route string, took time.Duration) {
	if o := w.observer.Load(); o != nil {
		(*o).RouteServed(route, took)
	}
}
