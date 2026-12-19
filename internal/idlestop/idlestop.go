// Package idlestop is the words a browser deployment's idle stop is judged in (#2256): what
// the controller reads of its ledger, its edge and its node (Facts), and the one rule that
// says whether its host may stop now and, if it may, when it must be woken (Judge). It
// decides from what is proved and from nothing else: a fact the controller could not read is
// a reason to stay up, never one to stop.
//
// A leaf of the standard library: the reads are alloc's and internal/app's, the stop's and
// the wake's internal/app's.
package idlestop

import (
	"slices"
	"time"
)

// MinWakeLead is the least time a wake may be ahead of a stop. A start is refused while the
// host is still stopping (a stop took 15.8 to 19.3 s, measured 2026-12-19), Scheduler invokes
// a one-time schedule up to a minute after its time, and an update close to that time may
// still fire the schedule it replaced, so a host whose next due work is nearer than this
// stays up.
const MinWakeLead = 10 * time.Minute

// Reason is why a host may not stop now, from a closed set.
type Reason string

// The reasons a host stays up.
const (
	// ReasonUnread is a fact the controller could not read.
	ReasonUnread Reason = "unread"
	// ReasonStarted is a controller that has not run for its whole idle window: a start
	// counts as activity.
	ReasonStarted Reason = "started_recently"
	// ReasonRequest is an edge request in flight, or one served within the idle window.
	ReasonRequest Reason = "request"
	// ReasonSession is a browser session in any state but ended.
	ReasonSession Reason = "session"
	// ReasonCompute is a workspace compute not yet proved gone, whatever its kind.
	ReasonCompute Reason = "compute"
	// ReasonBuild is a golden building or publishing.
	ReasonBuild Reason = "build"
	// ReasonRollout is an open rollout.
	ReasonRollout Reason = "rollout"
	// ReasonNode is a node that is not this host's one live node, its upgrade claim none.
	ReasonNode Reason = "node"
	// ReasonDueSoon is due work (a keep-alive slot or a webhook's retry) nearer than
	// MinWakeLead, or past due.
	ReasonDueSoon Reason = "due_soon"
)

// Facts is what the controller read, each part with whether it could read it.
type Facts struct {
	// Now is the controller's clock when it read them.
	Now time.Time
	// StartedAt is when this controller began to serve.
	StartedAt time.Time

	// Ledger is false when the ledger's facts below could not be read.
	Ledger bool
	// OpenSessions, OpenComputes and Building count what is under way.
	OpenSessions, OpenComputes, Building int
	// RolloutOpen says a rollout is open.
	RolloutOpen bool
	// NextKeepAlive and NextWebhook are the earliest due keep-alive slot and owed webhook
	// retry, each zero when there is none.
	NextKeepAlive, NextWebhook time.Time

	// Edge is false when the edge's activity could not be read.
	Edge bool
	// InFlight is the edge's requests not yet answered.
	InFlight int
	// LastRequest is when the edge last finished a request, zero for none since it began.
	LastRequest time.Time

	// Node is false when the node's facts could not be read.
	Node bool
	// Nodes counts the hosts registered and not decommissioned; LiveNode says the one is in
	// contact; NodeClaimNone says its last reported upgrade claim is none.
	Nodes         int
	LiveNode      bool
	NodeClaimNone bool
}

// Verdict is the judge's answer: whether the host may stop, why not, and the wake it needs.
type Verdict struct {
	// Stop says every condition is proved.
	Stop bool
	// Reasons are why it may not, sorted, each once; empty when Stop.
	Reasons []Reason
	// Wake is when the host must be woken, the earliest due work; zero when there is none,
	// and a stopped host is then woken only by its waker.
	Wake time.Time
}

// Judge answers whether a host whose controller read f may stop, given its idle window after.
func Judge(f Facts, after time.Duration) Verdict {
	var reasons []Reason

	add := func(r Reason) {
		if !slices.Contains(reasons, r) {
			reasons = append(reasons, r)
		}
	}

	if f.Now.IsZero() || after <= 0 {
		add(ReasonUnread)
	}

	if f.StartedAt.IsZero() || f.Now.Sub(f.StartedAt) < after {
		add(ReasonStarted)
	}

	if !f.Edge {
		add(ReasonUnread)
	} else if f.InFlight != 0 || (!f.LastRequest.IsZero() && f.Now.Sub(f.LastRequest) < after) {
		add(ReasonRequest)
	}

	if !f.Node {
		add(ReasonUnread)
	} else if f.Nodes != 1 || !f.LiveNode || !f.NodeClaimNone {
		add(ReasonNode)
	}

	var wake time.Time

	if !f.Ledger {
		add(ReasonUnread)
	} else {
		if f.OpenSessions != 0 {
			add(ReasonSession)
		}

		if f.OpenComputes != 0 {
			add(ReasonCompute)
		}

		if f.Building != 0 {
			add(ReasonBuild)
		}

		if f.RolloutOpen {
			add(ReasonRollout)
		}

		wake = earliest(f.NextKeepAlive, f.NextWebhook)
		if !wake.IsZero() && wake.Sub(f.Now) < MinWakeLead {
			add(ReasonDueSoon)
		}
	}

	if len(reasons) != 0 {
		slices.Sort(reasons)

		return Verdict{Reasons: reasons, Wake: wake}
	}

	return Verdict{Stop: true, Wake: wake}
}

// earliest is the earlier of two times, a zero one being none.
func earliest(a, b time.Time) time.Time {
	switch {
	case a.IsZero():
		return b
	case b.IsZero() || a.Before(b):
		return a
	default:
		return b
	}
}
