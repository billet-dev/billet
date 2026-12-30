package server

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/state"
)

// A LEASE ITS NODE HOLDS IS RENEWED BY ITS NODE ALONE, and a quarantined one by nobody here. A control plane that restarted holds none of the
// jobs it left running, whose nodes took them over; a completion of one ends it and takes back no renewal,
// before its machine is asked for, while it is, or after an answer that ended nothing.
func TestACompletionTakesBackNoLeaseItsNodeHolds(t *testing.T) {
	t.Parallel()

	for _, phase := range []alloc.Phase{alloc.PhaseCustody, alloc.PhaseTeardown, alloc.PhaseQuarantine} {
		for name, answer := range map[string]error{
			"destroyed":       nil,
			"still in hand":   dispatch.ErrCustody,
			"not reached":     dispatch.ErrHolderUnavailable,
			"failed some way": errors.New("the node could not"),
		} {
			t.Run(string(phase)+" "+name, func(t *testing.T) {
				t.Parallel()

				s := newCompletionStates(t)
				s.answer = answer
				lease := s.open(t, s.own, "host-1", statesRequest)
				s.journal(t, lease, "")
				if err := execAll(s.db, `UPDATE leases SET phase = '`+string(phase)+`' WHERE id = '`+lease.ID+`'`); err != nil {
					t.Fatal(err)
				}
				s.restart(t)

				var during []string
				s.during = func() { during = append(during, s.holding()) }
				if err := s.l.handle(t.Context(), &Message{MessageID: 5, Statistics: &Statistics{},
					Completed: []dispatch.Job{finishedJob(lease, "Succeeded")}}); err != nil {
					t.Fatal(err)
				}
				if got := s.holding(); got != "" {
					t.Errorf("once the message is handled this listener renews %s, as its node does", got)
				}
				s.settle(t)

				if len(during) == 0 {
					t.Fatal("its machine was never asked for")
				}
				for i, got := range during {
					if got != "" {
						t.Errorf("while destroy %d is out this listener renews %s, as its node does", i+1, got)
					}
				}
				if got := s.holding(); got != "" {
					t.Errorf("after the answer this listener renews %s, as its node does", got)
				}
				current, err := s.a.Lease(t.Context(), lease.ID)
				if over := errors.Is(err, alloc.ErrLeaseNotFound); over != (answer == nil) || err != nil && !over {
					t.Errorf("answered %v, its lease reads %+v, %v", answer, current, err)
				}
			})
		}
	}
}

// NOR FOR AS LONG AS A FAILED JOB'S MACHINE IS KEPT for someone to look at.
func TestAHoldAfterARestartTakesBackNoLeaseItsNodeHolds(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.journal(t, lease, "")
	if err := execAll(s.db, `UPDATE leases SET phase = 'custody' WHERE id = '`+lease.ID+`'`); err != nil {
		t.Fatal(err)
	}
	s.restart(t)
	s.l.holdOnFailure = time.Hour

	s.delivers(t, finishedJob(lease, "Failed"))

	entry := s.l.work(workID(lease.ID))
	if entry == nil || !entry.held || len(s.asked) != 0 {
		t.Fatalf("kept %+v after %q, want its machine held", entry, s.asked)
	}
	if got := s.holding(); got != "" {
		t.Errorf("while its machine is held this listener renews %s, as its node does", got)
	}
}

// A NODE THAT RESTARTED UNDER A SERVING CONTROL PLANE RENEWS ALONE what its new process took over: this
// listener still holds the job, says nothing of a lost lease and moves no expiry, and a lease it alone renews
// keeps moving beside it.
func TestAListenerRenewsNoLeaseItsRestartedNodeTookOver(t *testing.T) {
	t.Parallel()

	for _, phase := range []alloc.Phase{alloc.PhaseCustody, alloc.PhaseTeardown} {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			taken := s.open(t, s.own, "host-1", statesRequest)
			ours := s.open(t, s.own, "host-1", statesRequest+1)
			s.holds(taken)
			s.holds(ours)
			for _, lease := range []*alloc.Lease{taken, ours} {
				if err := s.a.Advance(t.Context(), lease.ID, lease.Epoch, alloc.PhaseLaunching); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.a.Advance(t.Context(), taken.ID, taken.Epoch, phase); err != nil {
				t.Fatal(err)
			}

			expiry := func(lease *alloc.Lease) string {
				t.Helper()

				var at string
				if err := s.db.View(t.Context(), func(q state.Querier) error {
					return q.QueryRowContext(t.Context(),
						`SELECT expires_at FROM leases WHERE id = '`+lease.ID+`'`).Scan(&at)
				}); err != nil {
					t.Fatal(err)
				}

				return at
			}
			takenAt, oursAt := expiry(taken), expiry(ours)
			for range 3 {
				time.Sleep(2 * time.Millisecond)
				s.l.heartbeatPass(t.Context())
			}

			if got := expiry(taken); got != takenAt {
				t.Errorf("the lease its node renews was renewed here: %s, was %s", got, takenAt)
			}
			if got := expiry(ours); got <= oursAt {
				t.Errorf("the lease only this listener renews was not: %s, was %s", got, oursAt)
			}
			if got := s.holding(); got != taken.ID {
				t.Errorf("the listener holds %q, want the job its node runs on", got)
			}

			// ITS NODE RENEWS IT.
			if err := s.a.Heartbeat(t.Context(), taken.ID, taken.Epoch); err != nil {
				t.Fatal(err)
			}
			if got := expiry(taken); got <= takenAt {
				t.Errorf("its node's own renewal moved nothing: %s, was %s", got, takenAt)
			}
		})
	}
}

// A LEASE ITS NODE RENEWS IS NO SILENCE OF THE LEDGER'S, however long it goes unrenewed here: nothing is
// said of one, the job stays held, and its machine is left alone.
func TestALeaseItsNodeRenewsIsNoSilence(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostLease(t)
		if err := f.a.Advance(t.Context(), f.lease.ID, f.lease.Epoch, alloc.PhaseCustody); err != nil {
			t.Fatal(err)
		}

		for range 8 {
			time.Sleep(lostLeaseTTL / 2)
			if err := f.a.Heartbeat(t.Context(), f.lease.ID, f.lease.Epoch); err != nil {
				t.Fatalf("its node's renewal: %v", err)
			}
			f.pass(t, t.Context())
			f.untouched(t, "while its node renews it")
			if !f.held() {
				t.Fatal("the listener let go of a job whose node renews its lease")
			}
		}

		if f.said(saidSilent) != 0 || f.said(saidBack) != 0 || f.told.silent != 0 {
			t.Fatalf("a ledger that answered every pass was told as silent %d times:\n%s", f.told.silent, f.log)
		}

		// ITS ANSWER IS AN ANSWER: a silence is counted from the last one, and ended by the next.
		silent, cancel := context.WithCancel(t.Context())
		cancel()
		f.pass(t, silent)
		if f.said(saidSilent) != 0 {
			t.Fatalf("one unanswered pass was told as a silence:\n%s", f.log)
		}
		time.Sleep(lostLeaseTTL + time.Second)
		f.pass(t, silent)
		if f.said(saidSilent) != 1 {
			t.Fatalf("a silence longer than a lease lives was told %d times:\n%s", f.said(saidSilent), f.log)
		}
		if err := f.a.Heartbeat(t.Context(), f.lease.ID, f.lease.Epoch); err != nil {
			t.Fatal(err)
		}
		f.pass(t, t.Context())
		if f.said(saidBack) != 1 {
			t.Fatalf("the answer that ended the silence was told %d times:\n%s", f.said(saidBack), f.log)
		}
	})
}
