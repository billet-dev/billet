package metrics

import (
	"fmt"

	"github.com/prometheus/client_golang/prometheus"
)

// EdgeObserver counts what the edge took out of a preview's requests that a front end
// covering the preview domain adds (ADR-045). It satisfies internal/edge's
// PreviewObserver by its method alone, so the edge imports no metrics library.
type EdgeObserver struct {
	stripped *prometheus.CounterVec
	known    map[string]bool
	dropped  prometheus.Counter
}

// EdgeObserver registers and returns the edge's metrics. Every reason is reported
// from the start, so a rate over one that has not happened reads zero rather than
// absent; a value outside them is counted as "other".
func (r *Registry) EdgeObserver(reasons []string) (*EdgeObserver, error) {
	o := &EdgeObserver{
		stripped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "billet_edge_preview_stripped_total",
			Help: "Requests addressed to a workspace's preview host that carried what an identity front end " +
				"covering the preview domain adds, by reason (cloudflare_access: Cloudflare Access's fields or " +
				"cookies; assertion: a configured issuer's assertion header or cookie; issuer_token: a trusted " +
				"issuer's token for the edge's own audience in an authorization field), counted as each arrives, " +
				"whether it is then proxied without them, handed off or refused. A count is strong evidence the " +
				"preview contract is not kept (ADR-045), unless a client sent such a field itself.",
		}, []string{"reason"}),
		known: map[string]bool{otherCause: true},
		dropped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "billet_edge_audit_uses_dropped_total",
			Help: "Uses of the API by applications' keys the edge counted and could not record in the audit " +
				"(#1029): a minute's distinct uses past what it holds between writes, or a write that failed. A " +
				"write whose commit went unanswered is counted here and may also have been recorded. Rising, the " +
				"audit counts fewer uses than were made.",
		}),
	}

	if err := r.reg.Register(o.stripped); err != nil {
		return nil, fmt.Errorf("metrics: register the edge's: %w", err)
	}

	if err := r.reg.Register(o.dropped); err != nil {
		return nil, fmt.Errorf("metrics: register the edge's: %w", err)
	}

	for _, reason := range reasons {
		o.known[reason] = true
	}
	for reason := range o.known {
		o.stripped.WithLabelValues(reason)
	}

	return o, nil
}

// AuditUsesDropped counts n keys' uses the edge could not record.
func (o *EdgeObserver) AuditUsesDropped(n int) { o.dropped.Add(float64(n)) }

// PreviewStripped counts one request's breach by its reason.
func (o *EdgeObserver) PreviewStripped(reason string) {
	if !o.known[reason] {
		reason = otherCause
	}

	o.stripped.WithLabelValues(reason).Inc()
}
