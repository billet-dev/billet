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

// StartupLead is how long before its due work a stopped host is woken: a start to its node
// registered took 37 to 40 s (measured 2026-12-19), and work that comes due before the node can
// take it is skipped and moved on, so the host is up well before.
const StartupLead = 5 * time.Minute

// MinAwake is the least a controller runs before its host may stop, whatever its window: the
// workspace controller's first sweep runs before the node registers, and its next, ten minutes
// on, is the one that reclaims what a failed build left (#2256).
const MinAwake = 15 * time.Minute

// InventoryWithin is how fresh a node's report of what it runs must be: it reports every sweep,
// five minutes apart, and a sweep whose listing failed reports nothing, so a report older than
// two sweeps is one the node could not refresh.
const InventoryWithin = 11 * time.Minute

// MaxSleep is the longest a stopped host sleeps with nothing due: what the plane does on its
// own clock and owes no one a time for (retention, the removal of a failed context's object, a
// golden's reclaimed image) runs at least this often.
const MaxSleep = 24 * time.Hour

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
	// ReasonLease is a runner lease not ended, which a deployment that once ran jobs may hold.
	ReasonLease Reason = "lease"
	// ReasonGolden is a golden the reconciler still owes something: building, publishing,
	// retired or being removed.
	ReasonGolden Reason = "golden"
	// ReasonOperator is an operator's drain (admission sealed, or the compute barrier asked),
	// or a host an operator cordoned.
	ReasonOperator Reason = "operator"
	// ReasonRollout is an open rollout.
	ReasonRollout Reason = "rollout"
	// ReasonNode is a node that is not this host's one lambda-microvm node, in contact by the
	// ledger and the plane at one registration, its upgrade claim none.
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
	// OpenSessions, OpenComputes, OpenLeases and Unsettled count what is under way.
	OpenSessions, OpenComputes, OpenLeases, Unsettled int
	// RolloutOpen says a rollout is open, Operator that an operator's drain or cordon is.
	RolloutOpen, Operator bool
	// NextKeepAlive, NextWebhook and NextAlert are the earliest due keep-alive slot, owed
	// webhook retry and owed alert notice, each zero when there is none.
	NextKeepAlive, NextWebhook, NextAlert time.Time

	// Edge is false when the edge's activity could not be read.
	Edge bool
	// InFlight is the edge's requests not yet answered.
	InFlight int
	// LastRequest is when the edge last finished a request, zero for none since it began.
	LastRequest time.Time

	// Node is false when the node's facts could not be read.
	Node bool
	// Nodes counts the hosts registered and not decommissioned. LiveNode says the one is a
	// lambda-microvm node in contact by both the ledger and the plane, the plane having heard
	// from it within its own contact window, at the registration the ledger holds, and that it
	// reported under that registration running nothing; NodeClaimNone says its last reported
	// upgrade claim, of that registration, is none.
	Nodes         int
	LiveNode      bool
	NodeClaimNone bool
	// NodeInventoryAt is when the one node's report of what it runs arrived; one in the future,
	// a clock set back since, is no age at all.
	NodeInventoryAt time.Time
}

// Verdict is the judge's answer: whether the host may stop, why not, and the wake it needs.
type Verdict struct {
	// Stop says every condition is proved.
	Stop bool
	// Reasons are why it may not, sorted, each once; empty when Stop.
	Reasons []Reason
	// Due is the earliest due work, zero for none.
	Due time.Time
	// Wake is when the host must be woken: StartupLead before Due, and never later than
	// MaxSleep from now.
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

	if f.StartedAt.IsZero() || f.Now.Sub(f.StartedAt) < max(after, MinAwake) {
		add(ReasonStarted)
	}

	if !f.Edge {
		add(ReasonUnread)
	} else if f.InFlight != 0 || (!f.LastRequest.IsZero() && f.Now.Sub(f.LastRequest) < after) {
		add(ReasonRequest)
	}

	if !f.Node {
		add(ReasonUnread)
	} else if age := f.Now.Sub(f.NodeInventoryAt); f.Nodes != 1 || !f.LiveNode || !f.NodeClaimNone || age < 0 ||
		age > InventoryWithin {
		add(ReasonNode)
	}

	var due, wake time.Time

	if !f.Ledger {
		add(ReasonUnread)
	} else {
		if f.OpenSessions != 0 {
			add(ReasonSession)
		}

		if f.OpenComputes != 0 {
			add(ReasonCompute)
		}

		if f.OpenLeases != 0 {
			add(ReasonLease)
		}

		if f.Unsettled != 0 {
			add(ReasonGolden)
		}

		if f.RolloutOpen {
			add(ReasonRollout)
		}

		if f.Operator {
			add(ReasonOperator)
		}

		due = earliest(earliest(f.NextKeepAlive, f.NextWebhook), f.NextAlert)
		if !due.IsZero() {
			wake = due.Add(-StartupLead)
			if wake.Sub(f.Now) < MinWakeLead {
				add(ReasonDueSoon)
			}
		}

		if !f.Now.IsZero() {
			wake = earliest(wake, f.Now.Add(MaxSleep))
		}
	}

	if len(reasons) != 0 {
		slices.Sort(reasons)

		return Verdict{Reasons: reasons, Due: due, Wake: wake}
	}

	return Verdict{Stop: true, Due: due, Wake: wake}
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
