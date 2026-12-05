package app

import (
	"sync/atomic"

	"github.com/junioryono/billet/internal/edge"
	"github.com/junioryono/billet/internal/metrics"
)

// The edge tells its breaches of the preview contract through edge.PreviewObserver, and
// the keys' uses it could not record through edge.AuditObserver (#1029), which
// internal/metrics satisfies without importing the edge. The edge finds the second by an
// assertion, so a method lost here would make it silent rather than refused.
var (
	_ edge.PreviewObserver = (*metrics.EdgeObserver)(nil)
	_ edge.PreviewObserver = (*previewCounter)(nil)
	_ edge.AuditObserver   = (*metrics.EdgeObserver)(nil)
	_ edge.AuditObserver   = (*previewCounter)(nil)
)

// previewCounter is what the edge is handed to count its breaches through: the
// metrics endpoint's counter once one attaches, and nothing before or without one.
type previewCounter struct {
	to atomic.Pointer[metrics.EdgeObserver]
}

// PreviewStripped counts one breach where a counter is attached.
func (p *previewCounter) PreviewStripped(reason string) {
	if p == nil {
		return
	}
	if o := p.to.Load(); o != nil {
		o.PreviewStripped(reason)
	}
}

// AuditUsesDropped counts keys' uses the edge could not record, where a counter is
// attached.
func (p *previewCounter) AuditUsesDropped(n int) {
	if p == nil {
		return
	}
	if o := p.to.Load(); o != nil {
		o.AuditUsesDropped(n)
	}
}

// EdgeMetrics is the edge's breaches of the preview contract (ADR-045) as metrics:
// what a front end covering the preview domain adds, counted by reason as the edge
// takes it out, through the plane's previewCounter, whichever of the endpoint and the
// edge starts first. A control plane that serves no edge, or no previews, counts none.
func (cp *ControlPlane) EdgeMetrics() MetricsSource {
	return MetricsSource{
		name: "edge",
		attach: func(reg *metrics.Registry) error {
			o, err := reg.EdgeObserver(edge.PreviewBreaches())
			if err != nil {
				return err
			}
			cp.previewObserver.to.Store(o)

			return nil
		},
	}
}
