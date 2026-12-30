package server

import (
	"sync/atomic"
	"time"
)

// ListenerObserver is told how long a tier's listener spent on each step of its loop, so
// a tier that has stopped hearing GitHub can be seen without joining billet's times to
// GitHub's by hand (#708). internal/metrics satisfies it by its methods alone, so this
// package imports no metrics library.
//
// CALLED ON THE LISTENER'S OWN GOROUTINES: an implementation returns at once and touches
// nothing that could reach the ledger or the network.
type ListenerObserver interface {
	// PollTook is one poll of GitHub that was answered, a message or none.
	PollTook(tier string, took time.Duration)
	// PollGapTook is from one poll's answer to the next poll being sent, when nothing
	// was asking GitHub for this tier's messages.
	PollGapTook(tier string, took time.Duration)
	// MessageHandled is one delivered message, from its handling starting to it ending.
	MessageHandled(tier string, took time.Duration)
	// TeardownTook is one completion, from its being handed to the cleanup loop to that
	// loop settling it, retries included.
	TeardownTook(tier string, took time.Duration)
	// AssignmentsKept is n direct assignments the tier kept that it had not kept before
	// (#950).
	AssignmentsKept(tier string, n int)
	// KeptBoughtOutOfTurn is one runner bought ahead of the admission order for a kept
	// assignment that had waited KeptAssignmentUrgency.
	KeptBoughtOutOfTurn(tier string)
	// KeptCancelled is one kept assignment GitHub cancelled before any runner took it:
	// at its pickup deadline, or by a person.
	KeptCancelled(tier string)
	// UnnamedCompletion is one job that ended without being cancelled and whose completion
	// named no runner, so nothing was ended for it.
	UnnamedCompletion(tier string)
	// LedgerSilent is one silence of the ledger longer than a lease lasts, while the tier
	// had running jobs to renew.
	LedgerSilent(tier string)
	// StepTook is one step of the work between a poll's answer and the next poll, one
	// of the Step names (#1772).
	StepTook(tier, step string, took time.Duration)
}

// The steps between one poll's answer and the next poll, in the order the loop takes
// them, a closed set a metric is labelled by. Every moment of the gap is one step's
// but a delivered message's own handling, which is MessageHandled's, between
// StepMessageAdmission and StepAfterMessage.
const (
	// StepCarried is what a pass ran after the last step it named when it ended early:
	// a cancellation, a drain's end, a message left unacknowledged for redelivery.
	StepCarried = "carried"
	// StepRecoverSession is a failed poll's or acknowledgement's recovery: the
	// capacity reported unknown and the session replaced, its backoff included.
	StepRecoverSession = "recover_session"
	// StepDrain is the top of the loop: a launch's failure, and the drain's checks.
	StepDrain = "drain"
	// StepStrandedEscrow is releasing escrow no lease will use.
	StepStrandedEscrow = "stranded_escrow"
	// StepAdoptedCapacity is refreshing the capacity adopted from a predecessor.
	StepAdoptedCapacity = "adopted_capacity"
	// StepAdmission is asking whether the deployment is sealed (markAdmission).
	StepAdmission = "admission"
	// StepForceDestroy is carrying out an operator's force-destroy, if one is asked.
	StepForceDestroy = "force_destroy"
	// StepRemadeCheck is asking, every remadeCheckEvery, whether the tier's scale set was made
	// again under another id (#2377).
	StepRemadeCheck = "remade_check"
	// StepReconcilePool is reconciling the pool to GitHub's assigned count before a poll.
	StepReconcilePool = "reconcile_pool"
	// StepReportCapacity is reporting the capacity a poll is about to advertise.
	StepReportCapacity = "report_capacity"
	// StepPublishCapacity is publishing the capacity a poll's answer confirmed.
	StepPublishCapacity = "publish_capacity"
	// StepMessageAdmission is asking admission again and releasing escrow above what a
	// delivered message can use, before it is handled.
	StepMessageAdmission = "message_admission"
	// StepAfterMessage is what follows a handled message: escrow handed back, the
	// acknowledgement's failure if any, escrow released and the capacity reported.
	StepAfterMessage = "after_message"
	// StepHandBackEscrow is handing back escrow an empty poll left idle.
	StepHandBackEscrow = "hand_back_escrow"
	// StepIdleReconcilePool is reconciling the pool after an empty poll.
	StepIdleReconcilePool = "idle_reconcile_pool"
	// StepReleaseEscrow is releasing escrow above the target after an empty poll.
	StepReleaseEscrow = "release_escrow"
	// StepIdleReportCapacity is reporting the capacity after an empty poll.
	StepIdleReportCapacity = "idle_report_capacity"
)

// Steps is every step name, for a metric that declares its labels.
var Steps = []string{StepCarried, StepRecoverSession, StepDrain, StepStrandedEscrow, StepAdoptedCapacity,
	StepAdmission, StepForceDestroy, StepRemadeCheck, StepReconcilePool, StepReportCapacity, StepPublishCapacity,
	StepMessageAdmission, StepAfterMessage, StepHandBackEscrow, StepIdleReconcilePool, StepReleaseEscrow,
	StepIdleReportCapacity}

// stepped tells how long since *since one step took, and starts the next from now.
func (l *Listener) stepped(since *time.Time, step string) {
	now := time.Now()
	l.timings.stepTook(l.tier, step, now.Sub(*since))
	*since = now
}

// ListenerTimings is where a control plane's listeners report their times, and what the
// metrics endpoint connects to once it is serving, which may be before or after they
// start. A nil one, or one nothing observes, tells nothing.
type ListenerTimings struct {
	observer atomic.Pointer[ListenerObserver]
}

// Observe sets what these timings tell; nil tells nothing. It may be called while
// listeners run.
func (t *ListenerTimings) Observe(o ListenerObserver) {
	if o == nil {
		t.observer.Store(nil)

		return
	}

	t.observer.Store(&o)
}

// Current is what these timings tell now, or nil if nothing.
func (t *ListenerTimings) Current() ListenerObserver {
	if t == nil {
		return nil
	}

	o := t.observer.Load()
	if o == nil {
		return nil
	}

	return *o
}

func (t *ListenerTimings) pollTook(tier string, took time.Duration) {
	if o := t.Current(); o != nil {
		o.PollTook(tier, took)
	}
}

func (t *ListenerTimings) pollGapTook(tier string, took time.Duration) {
	if o := t.Current(); o != nil {
		o.PollGapTook(tier, took)
	}
}

func (t *ListenerTimings) messageHandled(tier string, took time.Duration) {
	if o := t.Current(); o != nil {
		o.MessageHandled(tier, took)
	}
}

func (t *ListenerTimings) teardownTook(tier string, took time.Duration) {
	if o := t.Current(); o != nil {
		o.TeardownTook(tier, took)
	}
}

func (t *ListenerTimings) keptAssignments(tier string, n int) {
	if o := t.Current(); o != nil && n > 0 {
		o.AssignmentsKept(tier, n)
	}
}

func (t *ListenerTimings) keptBoughtOutOfTurn(tier string) {
	if o := t.Current(); o != nil {
		o.KeptBoughtOutOfTurn(tier)
	}
}

func (t *ListenerTimings) stepTook(tier, step string, took time.Duration) {
	if o := t.Current(); o != nil {
		o.StepTook(tier, step, took)
	}
}

func (t *ListenerTimings) ledgerSilent(tier string) {
	if o := t.Current(); o != nil {
		o.LedgerSilent(tier)
	}
}

func (t *ListenerTimings) keptCancelled(tier string) {
	if o := t.Current(); o != nil {
		o.KeptCancelled(tier)
	}
}

func (t *ListenerTimings) unnamedCompletion(tier string) {
	if o := t.Current(); o != nil {
		o.UnnamedCompletion(tier)
	}
}
