package app

import (
	"context"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/idlestop"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/upgradeclaim"
)

// idleEvery is how often the idle stop judges its deployment.
const idleEvery = 30 * time.Second

// idleObserveWithin bounds one observation: one that took longer is unread, since a request
// that opened a session after its ledger read could have ended and aged out of the window
// before its clock was read.
const idleObserveWithin = 30 * time.Second

// edgeActivity is the served edge's activity, for the idle stop: its requests in flight and
// when its last one ended.
type edgeActivity interface {
	Activity() (int, time.Time)
}

// edgeActivityRef holds the edge the controller serves once it serves one, while it serves:
// none before, with no edge, or once it stopped serving, whose quiet is not a deployment's.
type edgeActivityRef struct {
	v atomic.Pointer[edgeActivityBox]
}

type edgeActivityBox struct {
	edge    edgeActivity
	serving <-chan struct{}
}

// store holds e, served until serving closes.
func (r *edgeActivityRef) store(e edgeActivity, serving <-chan struct{}) {
	r.v.Store(&edgeActivityBox{edge: e, serving: serving})
}

func (r *edgeActivityRef) load() edgeActivity {
	b := r.v.Load()
	if b == nil {
		return nil
	}

	select {
	case <-b.serving:
		return nil
	default:
		return b.edge
	}
}

// idleLedger is what the idle stop reads of the ledger.
type idleLedger interface {
	IdleLedger(ctx context.Context) (alloc.IdleLedger, error)
	KeepAliveHold(ctx context.Context, window time.Duration, limit int) (room, owed time.Time, err error)
}

// idlePlane is the plane's word on a node: the registration it holds it at, whether it has heard
// from it within its contact window, and whether its own view of the node's inventory is whole
// and empty.
type idlePlane interface {
	ContactOf(name string) (nodeplane.Contact, bool)
	// AskClaim asks the node to read its host's upgrade claim again, for the stop named stop.
	AskClaim(name, stop string, epoch int64) (string, bool)
}

// idleJudge judges, on the controller alone, whether its browser deployment's host may stop
// (#2256). It stops nothing yet: it reads what decides, says what it found each time that
// changes, and is where the stop will ask (#2256 part B2).
type idleJudge struct {
	// keepAlives says this control plane fires keep-alives: with none configured, a slot left in
	// the ledger is fired by nothing, and is no work a stopped host must wake for.
	keepAlives bool
	// window and perWindow bound the keep-alive sessions the deployment starts: no more than
	// perWindow within any window.
	window    time.Duration
	perWindow int
	// heldRoom is when the cap has room for the slots the last observation found it holding, zero for none.
	heldRoom time.Time
	ledger   idleLedger
	plane    idlePlane
	edge     *edgeActivityRef
	after    time.Duration
	now      func() time.Time
	started  time.Time
	log      *slog.Logger
	last     idlestop.Verdict
	judged   bool
	// node is the one node the last observation read, "" when it read none or several, and
	// nodeEpoch the registration the ledger held it at.
	node      string
	nodeEpoch int64
}

// facts reads what the judge decides from, each part marked unread when it could not be read.
// own is the idle stop under way, whose cordon alone is not an operator's; nil for none.
//
// THE LEDGER FIRST, THEN THE EDGE AND THE PLANE, THEN THE CLOCK: a request that opens a session
// ends after the session is written, so an edge read after a ledger that saw no session sees
// that request, and the clock the verdict counts its window and its wake from is read last,
// never before a slow read.
func (j *idleJudge) facts(ctx context.Context, own *alloc.IdleStop) idlestop.Facts {
	f := idlestop.Facts{StartedAt: j.started}
	began := j.now()
	j.node, j.nodeEpoch, j.heldRoom = "", 0, time.Time{}

	// THE CAP BEFORE THE LEDGER: a session that fills it between the two is then one the ledger sees open.
	var hold keepAliveHold
	if j.keepAlives {
		hold.room, hold.owed, hold.err = j.ledger.KeepAliveHold(ctx, j.window, j.perWindow)
	}

	l, err := j.ledger.IdleLedger(ctx)
	if err != nil {
		j.log.Warn("the idle stop could not read the ledger; the host stays up", "error", err)
	} else {
		f.Ledger, f.Node = true, true
		f.OpenSessions, f.OpenComputes, f.OpenLeases = l.OpenSessions, l.OpenComputes, l.OpenLeases
		f.Unsettled, f.RolloutOpen = l.Unsettled, l.RolloutOpen
		f.Operator = l.BarrierOpen || !l.AdmissionOpen || othersCordon(l.Cordons, own)
		f.NextWebhook, f.NextAlert = l.NextWebhook, l.NextAlert
		if j.keepAlives {
			f.NextKeepAlive = j.nextKeepAlive(l.NextKeepAlive, hold)
		}
		f.Nodes = len(l.Nodes)

		if len(l.Nodes) == 1 {
			n := l.Nodes[0]
			j.node, j.nodeEpoch = n.Name, n.Epoch

			// THE ONE NODE IS THIS HOST'S ONLY AS BOTH THE LEDGER AND THE PLANE HOLD IT, at one
			// registration, the plane having heard from it within its contact window, and only
			// as a lambda-microvm node that said under that registration it runs nothing: a node
			// the plane has forgotten, or holds at another registration, or that still runs an
			// instance (the ledger's or not), is not idle.
			contact, held := j.plane.ContactOf(n.Name)
			f.LiveNode = n.Live && held && contact.InContact && contact.Epoch == n.Epoch && contact.RunsNothing &&
				contact.Alone &&
				n.Provider == string(config.ProviderLambdaMicroVM) && n.Inventory && n.Running == 0
			f.NodeInventoryAt = n.InventoryAt

			// A CLAIM IS NONE ONLY AS THE HOST'S PRESENT REGISTRATION REPORTED IT, and decoded:
			// none reported, an earlier registration's, or one that does not decode is not none.
			if claim, err := upgradeclaim.Decode(n.Claim); err == nil && n.Current {
				f.NodeClaimNone = claim.State == upgradeclaim.StateNone
			}
		}
	}

	if e := j.edge.load(); e != nil {
		f.Edge = true
		f.InFlight, f.LastRequest = e.Activity()
	}

	f.Now = j.now()

	// AN OBSERVATION THAT TOOK TOO LONG IS UNREAD: its ledger and its edge may describe
	// moments a request could have opened and closed a session between.
	if f.Now.Sub(began) > idleObserveWithin {
		j.log.Warn("the idle stop's observation took too long to judge; the host stays up",
			"took", f.Now.Sub(began))

		f.Ledger = false
	}

	return f
}

// keepAliveHold is what KeepAliveHold answered.
type keepAliveHold struct {
	room, owed time.Time
	err        error
}

// nextKeepAlive is when the host must be up for a keep-alive, next being the earliest slot the ledger
// holds: a slot due already that the deployment's cap starts nothing for is owed only once the cap has room
// (#2535), and where that could not be read it is owed now.
func (j *idleJudge) nextKeepAlive(next time.Time, hold keepAliveHold) time.Time {
	if next.IsZero() || next.After(j.now()) {
		return next
	}

	switch {
	case hold.err != nil:
		j.log.Warn("could not read whether the keep-alive window has room; the host stays up for the slot due",
			"error", hold.err)

		return next
	case hold.room.IsZero():
		return next
	default:
		j.heldRoom = hold.room

		return hold.owed
	}
}

// keepAliveCap says whether cfg's control plane fires keep-alives, and the cap it starts them under: a window
// and how many may start within it.
func keepAliveCap(cfg *config.Config) (bool, time.Duration, int) {
	if cfg.Server.Browsers.Contexts == nil || cfg.Server.Browsers.Contexts.KeepAlive == nil {
		return false, 0, 0
	}

	set := cfg.Server.Browsers.Contexts.KeepAlive.Settings()

	return true, set.Window, set.MaxPerWindow
}

// othersCordon says a host is cordoned by anything but the idle stop own, or, with a stop under
// way, that its own cordon no longer stands: an operator's cordon, one taken at another time or
// by another actor, and an operator who lifted the stop's, are each an operator at work.
func othersCordon(cordons []alloc.IdleCordon, own *alloc.IdleStop) bool {
	ownStands := false

	for _, c := range cordons {
		if own == nil || c.Node != own.Node || c.CordonedAt != own.CordonedAt || c.Actor != alloc.IdleStopActor {
			return true
		}

		ownStands = true
	}

	return own != nil && !ownStands
}

// judge reads and judges once, saying the verdict when it differs from the last.
func (j *idleJudge) judge(ctx context.Context) idlestop.Verdict {
	v := idlestop.Judge(j.facts(ctx, nil), j.after)

	// SAID WHEN IT CHANGES: its stop, its reasons or its due work, never the daily cap on its
	// wake, which moves with the clock.
	if !j.judged || v.Stop != j.last.Stop || !slices.Equal(v.Reasons, j.last.Reasons) || !v.Due.Equal(j.last.Due) {
		reasons := make([]string, 0, len(v.Reasons))
		for _, r := range v.Reasons {
			reasons = append(reasons, string(r))
		}

		if v.Stop {
			j.log.Info("the deployment is idle; its host may stop", "due", v.Due, "wake", v.Wake)
		} else {
			j.log.Info("the deployment is not idle; its host stays up", "reasons", reasons)
		}
	}

	j.last, j.judged = v, true

	return v
}
