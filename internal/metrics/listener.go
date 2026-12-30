package metrics

import (
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// ListenerObserver counts how long each tier's listener spent on each step of its
// loop. It satisfies internal/server's ListenerObserver by its methods alone, so the
// server imports no metrics library.
type ListenerObserver struct {
	polls    *prometheus.HistogramVec
	gaps     *prometheus.HistogramVec
	messages *prometheus.HistogramVec
	teardown *prometheus.HistogramVec

	steps *prometheus.HistogramVec

	kept          *prometheus.CounterVec
	outOfTurn     *prometheus.CounterVec
	keptCancelled *prometheus.CounterVec
	ledgerSilent  *prometheus.CounterVec
	unnamed       *prometheus.CounterVec
}

// listenerBuckets run from a message handled at once to the 953 seconds one tier took to
// hear a completion on 2026-11-04. A healthy poll sits near GitHub's long poll of 50
// seconds, which the buckets around it show apart from the failures either side.
var listenerBuckets = []float64{
	0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 45, 60, 90, 120, 180, 300, 600, 900, 1800,
}

// stepBuckets run from a step that reads nothing to one held seconds behind the ledger
// or GitHub: every tier of the reference plane spent one to twenty seconds between
// polls on 2026-12-08 (#1772).
var stepBuckets = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20}

// ListenerObserver registers and returns the listener timing metrics.
func (r *Registry) ListenerObserver() (*ListenerObserver, error) {
	histogram := func(name, help string) *prometheus.HistogramVec {
		return prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: name, Help: help, Buckets: listenerBuckets,
		}, []string{"tier"})
	}

	counter := func(name, help string) *prometheus.CounterVec {
		return prometheus.NewCounterVec(prometheus.CounterOpts{Name: name, Help: help}, []string{"tier"})
	}

	o := &ListenerObserver{
		polls: histogram("billet_listener_poll_seconds",
			"How long each answered poll of GitHub took, a message or none. A long poll with nothing to "+
				"deliver waits about 50 seconds, so most of this is GitHub having nothing to say."),
		gaps: histogram("billet_listener_poll_gap_seconds",
			"From one poll's answer to the next poll being sent: how long nothing was asking GitHub for "+
				"this tier's messages. A rising tail is a tier that has stopped hearing its jobs start and finish."),
		messages: histogram("billet_listener_message_handling_seconds",
			"How long the listener took to handle each message GitHub delivered."),
		steps: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "billet_listener_step_seconds",
			Help: "How long each step of the work between one poll's answer and the next poll took, by tier " +
				"and step: what billet_listener_poll_gap_seconds is made of, but for a delivered message's " +
				"own handling, which billet_listener_message_handling_seconds has.",
			Buckets: stepBuckets,
		}, []string{"tier", "step"}),
		teardown: histogram("billet_listener_teardown_seconds",
			"From a finished job's completion being handed to the cleanup loop to that loop settling it, "+
				"retries included: how long a finished guest stayed charged after billet heard it finished."),
		kept: counter("billet_listener_assignments_kept_total",
			"Direct assignments the tier kept: acknowledged with a runner owed, until a runner takes each or "+
				"GitHub ends it."),
		outOfTurn: counter("billet_listener_kept_bought_out_of_turn_total",
			"Runners bought ahead of the admission order for a kept assignment that had waited two minutes, "+
				"so it is taken before GitHub's pickup deadline."),
		keptCancelled: counter("billet_listener_kept_cancelled_total",
			"Kept assignments GitHub cancelled before any runner took them: at their pickup deadline, after "+
				"which GitHub assigns the job again, or by a person."),
		ledgerSilent: counter("billet_listener_ledger_silences_total",
			"Times the ledger renewed none of the tier's running jobs for longer than a lease lasts; the "+
				"jobs are left running."),
		unnamed: counter("billet_listener_unnamed_completions_total",
			"Jobs that ended without being cancelled and whose completion named no runner, so nothing was "+
				"ended for them."),
	}

	for _, c := range []prometheus.Collector{o.polls, o.gaps, o.messages, o.steps, o.teardown, o.kept, o.outOfTurn,
		o.keptCancelled, o.ledgerSilent, o.unnamed} {
		if err := r.reg.Register(c); err != nil {
			return nil, fmt.Errorf("metrics: register the listener timings: %w", err)
		}
	}

	return o, nil
}

// PollTook records one answered poll.
func (o *ListenerObserver) PollTook(tier string, took time.Duration) {
	o.polls.WithLabelValues(tier).Observe(took.Seconds())
}

// PollGapTook records one gap between polls.
func (o *ListenerObserver) PollGapTook(tier string, took time.Duration) {
	o.gaps.WithLabelValues(tier).Observe(took.Seconds())
}

// MessageHandled records one delivered message's handling.
func (o *ListenerObserver) MessageHandled(tier string, took time.Duration) {
	o.messages.WithLabelValues(tier).Observe(took.Seconds())
}

// StepTook records one step between a poll's answer and the next poll.
func (o *ListenerObserver) StepTook(tier, step string, took time.Duration) {
	o.steps.WithLabelValues(tier, step).Observe(took.Seconds())
}

// TeardownTook records one completion's teardown.
func (o *ListenerObserver) TeardownTook(tier string, took time.Duration) {
	o.teardown.WithLabelValues(tier).Observe(took.Seconds())
}

// AssignmentsKept counts n assignments the tier newly kept.
func (o *ListenerObserver) AssignmentsKept(tier string, n int) {
	o.kept.WithLabelValues(tier).Add(float64(n))
}

// KeptBoughtOutOfTurn counts one runner bought ahead of the admission order for a kept
// assignment.
func (o *ListenerObserver) KeptBoughtOutOfTurn(tier string) {
	o.outOfTurn.WithLabelValues(tier).Inc()
}

// LedgerSilent counts one silence of the ledger that outlasted a running job's lease.
func (o *ListenerObserver) LedgerSilent(tier string) {
	o.ledgerSilent.WithLabelValues(tier).Inc()
}

// UnnamedCompletion counts one job that ended without being cancelled and whose completion
// named no runner.
func (o *ListenerObserver) UnnamedCompletion(tier string) {
	o.unnamed.WithLabelValues(tier).Inc()
}

// KeptCancelled counts one kept assignment GitHub cancelled before a runner took it.
func (o *ListenerObserver) KeptCancelled(tier string) {
	o.keptCancelled.WithLabelValues(tier).Inc()
}
