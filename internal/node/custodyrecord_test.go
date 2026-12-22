package node

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
)

// A STOP THAT LANDS AS A FINISHED JOB'S RELEASE BEGINS LEAVES THE TEARDOWN IN THE LEDGER. The process
// answers that it holds the lease, so the ledger must already say what for: its successor reads only
// that, and one that read custody left the finished job's guest running for ever (2026-12-22).
func TestAStopAsAReleaseBeginsLeavesTheTeardownForTheNextProcess(t *testing.T) {
	h := newHandoverHost(t)

	first, _ := h.process(t)
	h.launch(t, first)
	first.HandOver(t.Context())

	second, _ := h.process(t)
	if err := second.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if err := second.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}
	if lease, err := h.a.Lease(t.Context(), h.lease.ID); err != nil || lease.Phase != alloc.PhaseCustody {
		t.Fatalf("the adopted job's lease = %+v (%v), want custody, or this stages nothing", lease, err)
	}

	stopped, stop := context.WithCancel(t.Context())
	stop()
	if err := second.Destroy(stopped, h.lease.RequestID); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy under a stop = %v, want ErrCustody", err)
	}

	lease, err := h.a.Lease(t.Context(), h.lease.ID)
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	if lease.Phase != alloc.PhaseTeardown {
		t.Fatalf("the node answered that it holds the lease and the ledger says %s, want teardown", lease.Phase)
	}

	// THE NEXT PROCESS FINISHES IT, asked by nobody.
	third, _ := h.process(t)
	if err := third.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if err := third.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}
	if _, err := h.a.Lease(t.Context(), h.lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("the next process left the finished job's lease open: %v", err)
	}
	if outcome, err := h.a.HistoryOutcome(t.Context(), h.lease.ID); err != nil || outcome != string(alloc.PhaseDone) {
		t.Errorf("the job was recorded %q (%v), want done", outcome, err)
	}
}

// A TEARDOWN THAT COULD NOT BE RECORDED IS NOT ANSWERED AS HELD, which the control plane would take for
// an obligation in hand: it is could-not-tell, and the control plane asks again.
func TestACustodyAnswerWaitsForItsTeardownToBeRecorded(t *testing.T) {
	h := newHandoverHost(t)

	first, _ := h.process(t)
	h.launch(t, first)
	first.HandOver(t.Context())

	second, _ := h.process(t)
	if err := second.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	unrecorded := errors.New("the phase was lost on the way")
	h.rec.failAdvance.Store(&unrecorded)
	if err := second.Destroy(t.Context(), h.lease.RequestID); !errors.Is(err, unrecorded) ||
		errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy = %v, want the failed write and not ErrCustody", err)
	}

	h.rec.failAdvance.Store(nil)
	if err := second.Destroy(t.Context(), h.lease.RequestID); err != nil {
		t.Fatalf("the destroy asked again = %v, want it to finish", err)
	}
	if _, err := h.a.Lease(t.Context(), h.lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Errorf("the lease is still open after its compute went: %v", err)
	}
}

// AN ASYNCHRONOUS TEARDOWN IS IN THE LEDGER BY THE TIME THE NODE ANSWERS THAT IT HOLDS THE LEASE, with no
// tend in between; and one that could not be recorded leaves the lease to its listener, held by nobody here.
func TestAnUnconfirmedTeardownIsRecordedBeforeTheNodeTakesTheLease(t *testing.T) {
	h := newHandoverHost(t)
	h.p.asyncTeardown = true
	r, _ := h.process(t)
	h.launch(t, r)

	unrecorded := errors.New("the phase was lost on the way")
	h.rec.failAdvance.Store(&unrecorded)
	if err := r.Destroy(t.Context(), h.lease.RequestID); !errors.Is(err, unrecorded) ||
		errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy = %v, want the failed write and not ErrCustody", err)
	}
	r.mu.Lock()
	held := len(r.custody)
	r.mu.Unlock()
	if held != 0 {
		t.Fatalf("the node holds %d lease(s) it answered it does not, so two parties would renew", held)
	}

	h.rec.failAdvance.Store(nil)
	if err := r.Destroy(t.Context(), h.lease.RequestID); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("the destroy asked again = %v, want ErrCustody", err)
	}
	if lease, err := h.a.Lease(t.Context(), h.lease.ID); err != nil || lease.Phase != alloc.PhaseTeardown {
		t.Fatalf("the node answered that it holds the lease and the ledger says %+v (%v), want teardown", lease, err)
	}
}

// A TEARDOWN THAT LANDED THOUGH ITS ANSWER WAS LOST is taken up by the destroy asked again, even while the
// backend refuses: the listener reads teardown and renews no more, so this node must.
func TestATeardownRecordedWithItsAnswerLostIsTakenUpWhenAskedAgain(t *testing.T) {
	h := newHandoverHost(t)
	h.p.asyncTeardown = true
	r, _ := h.process(t)
	h.launch(t, r)

	lost := errors.New("the answer was lost on the way")
	h.rec.failAdvance.Store(&lost)
	h.rec.loseAdvance.Store(true)
	if err := r.Destroy(t.Context(), h.lease.RequestID); !errors.Is(err, lost) || errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy = %v, want the lost answer and not ErrCustody", err)
	}
	if lease, err := h.a.Lease(t.Context(), h.lease.ID); err != nil || lease.Phase != alloc.PhaseTeardown {
		t.Fatalf("the lease = %+v (%v), want teardown, or this stages nothing", lease, err)
	}

	h.rec.failAdvance.Store(nil)
	h.p.destroyErr = errors.New("the backend is throttling")
	if err := r.Destroy(t.Context(), h.lease.RequestID); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("the destroy asked again = %v, want ErrCustody", err)
	}
	// Its tend reports the backend's refusal; what matters is that it renews.
	tendErr := r.Tend(t.Context())
	if !slices.Contains(h.rec.sent(), "heartbeat "+h.lease.ID) {
		t.Errorf("the node answered that it holds the lease and does not renew it (tend: %v)", tendErr)
	}
}

// WHAT ELSE TAKES OVER A JOB WHOSE STOP WAS ACCEPTED TAKES A TEARDOWN: a supersession that made it custody
// would have every report of it refused by a ledger that already says teardown, and never look at the
// compute again; and a reclaim notice is no failure of a job that finished.
func TestAnAcceptedStopStaysATeardownWhoeverTakesItOver(t *testing.T) {
	h := newHandoverHost(t)
	h.p.asyncTeardown = true
	r, _ := h.process(t)
	h.launch(t, r)

	lost := errors.New("the answer was lost on the way")
	h.rec.failAdvance.Store(&lost)
	h.rec.loseAdvance.Store(true)
	if err := r.Destroy(t.Context(), h.lease.RequestID); !errors.Is(err, lost) {
		t.Fatalf("Destroy = %v, want the lost answer", err)
	}
	h.rec.failAdvance.Store(nil)

	r.mu.Lock()
	id := r.running[h.lease.RequestID].ID
	r.mu.Unlock()
	if err := r.handleInterruption(t.Context(), &provider.InterruptionNotice{InstanceID: id, Action: "terminate"}); err != nil {
		t.Fatalf("handleInterruption: %v", err)
	}
	if lease, err := h.a.Lease(t.Context(), h.lease.ID); err != nil || lease.FailureReason != "" {
		t.Fatalf("a reclaim notice made the finished job's lease %+v (%v), want no failure", lease, err)
	}

	r.Superseded()
	h.p.asyncTeardown = false
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend after the supersession: %v", err)
	}
	if _, err := h.a.Lease(t.Context(), h.lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("the superseded process left the finished job's lease open: %v", err)
	}
	if outcome, err := h.a.HistoryOutcome(t.Context(), h.lease.ID); err != nil || outcome != string(alloc.PhaseDone) {
		t.Errorf("the job was recorded %q (%v), want done", outcome, err)
	}
}

// A BACKEND THAT PROVES THE GUEST STOPPED SETTLES A TEARDOWN NO LEDGER WOULD RECORD.
func TestAProvedStopNeedsNoRecordedTeardown(t *testing.T) {
	h := newHandoverHost(t)
	h.p.asyncTeardown = true
	r, _ := h.process(t)
	h.launch(t, r)

	refused := errors.New("the ledger refuses the phase")
	h.rec.failAdvance.Store(&refused)
	if err := r.Destroy(t.Context(), h.lease.RequestID); !errors.Is(err, refused) {
		t.Fatalf("Destroy = %v, want the refused write", err)
	}

	h.p.asyncTeardown = false
	if err := r.Destroy(t.Context(), h.lease.RequestID); err != nil {
		t.Fatalf("the destroy that proved the guest stopped = %v, want nil", err)
	}
}

// A NODE RENEWS NO LEASE OF A JOB RUNNING UNDER THE PROCESS THAT LAUNCHED IT, a failed destroy of it
// included: its listener is the only renewer, and one that stopped on the failure would leave none.
func TestANodeRenewsNoLeaseOfARunningJob(t *testing.T) {
	h := newHandoverHost(t)
	r, _ := h.process(t)
	h.launch(t, r)
	h.p.destroyErr = errors.New("the backend is not answering")

	if err := r.Destroy(t.Context(), h.lease.RequestID); !errors.Is(err, h.p.destroyErr) {
		t.Fatalf("Destroy = %v, want the backend's failure", err)
	}
	h.rec.mu.Lock()
	h.rec.events = nil
	h.rec.mu.Unlock()
	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}
	if sent := h.rec.sent(); slices.Contains(sent, "heartbeat "+h.lease.ID) {
		t.Errorf("the node renewed a running job's lease: %v", sent)
	}
}

// A FAILED LAUNCH'S REASON IS RECORDED WITH ITS TEARDOWN, past a stop: a successor reads a teardown with no
// reason as a finished job's.
func TestAStopLeavesAFailedLaunchsReasonWithItsTeardown(t *testing.T) {
	h := newHandoverHost(t)
	r, _ := h.process(t)
	if err := h.a.Bind(t.Context(), h.lease.ID, h.lease.Epoch, h.host); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if err := h.a.Advance(t.Context(), h.lease.ID, h.lease.Epoch, alloc.PhaseLaunching); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	r.holdWithOutcome(h.lease, h.name, h.lease.RequestID, alloc.PhaseFailed)

	stopped, stop := context.WithCancel(t.Context())
	stop()
	if err := r.Destroy(stopped, h.lease.RequestID); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy under a stop = %v, want ErrCustody", err)
	}
	lease, err := h.a.Lease(t.Context(), h.lease.ID)
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	if lease.Phase != alloc.PhaseTeardown || lease.FailureReason != alloc.LaunchFailedReason {
		t.Errorf("the ledger says %s for %q, want teardown for %q", lease.Phase, lease.FailureReason,
			alloc.LaunchFailedReason)
	}
}

// A LEASE FENCED BY A QUARANTINE CAN RECORD NO TEARDOWN, and is still answered as held: the control plane
// asks whoever holds it again.
func TestAQuarantinedLeaseIsStillAnsweredAsHeld(t *testing.T) {
	h := newHandoverHost(t)
	r, _ := h.process(t)
	h.launch(t, r)
	h.p.asyncTeardown = true

	fenced := fmt.Errorf("%w: the reaper quarantined it", alloc.ErrFenced)
	h.rec.failAdvance.Store(&fenced)
	if err := r.Destroy(t.Context(), h.lease.RequestID); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy = %v, want ErrCustody", err)
	}
}
