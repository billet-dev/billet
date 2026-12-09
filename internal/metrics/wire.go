package metrics

import (
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// WireObserver counts how long each request of the node wire took, by its route. It
// satisfies internal/nodeplane's RouteObserver by its methods alone.
type WireObserver struct {
	requests *prometheus.HistogramVec
}

// wireBuckets run from a read the plane answers at once to a long poll's minute.
var wireBuckets = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 2.5, 5, 10, 30, 60, 120}

// WireObserver registers and returns the node wire's request metric.
func (r *Registry) WireObserver() (*WireObserver, error) {
	o := &WireObserver{requests: prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "billet_node_wire_request_seconds",
		Help: "How long each request of the node wire took the control plane, by the route it was served " +
			"under: a node's kill-switch lookup, which a node bounds at two seconds, a lease's renewal, a poll " +
			"for commands, which waits for one. The route is the routing table's pattern, never a lease or node.",
		Buckets: wireBuckets,
	}, []string{"route"})}

	if err := r.reg.Register(o.requests); err != nil {
		return nil, fmt.Errorf("metrics: register the node wire's request times: %w", err)
	}

	return o, nil
}

// RouteServed records one request.
func (o *WireObserver) RouteServed(route string, took time.Duration) {
	o.requests.WithLabelValues(route).Observe(took.Seconds())
}
