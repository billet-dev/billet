package server

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
)

// A RETIRING POOL MEMBER SERVES NOTHING, SO IT SUPPRESSES NO PURCHASE (#1199): its job finished and
// its deregistration from GitHub keeps failing, across reconciliations, while another job waits. It
// was counted active, so one waiting job and one such member bought nothing and the tier was marked
// served for as long as the deregistration failed. Now a runner is bought for the waiting job, and
// exactly one, while the retiring member's lease stays charged until its release is proved.
func TestARetiringMemberSuppressesNoPurchase(t *testing.T) {
	tiers := []config.Tier{tier("billet-4vcpu-a")}
	// ROOM FOR EIGHT, so only the reconciliation's own count, never the ceiling, holds it to one.
	a := newAllocator(t, alloc.Limits{MaxVCPU: 32, MaxMemory: 256 * config.GiB}, tiers)
	registry := &fakeRunnerRegistry{err: errors.New("github unavailable")}
	l := NewListener(a, tiers[0].Label, &fakeSession{}, WithRunner(&fakeRunner{}), WithRunnerRegistry(registry))

	if err := l.refillEscrow(t.Context()); err != nil {
		t.Fatalf("refill escrow: %v", err)
	}

	if err := l.handle(t.Context(), &Message{MessageID: 1,
		Assigned:   []dispatch.Job{{RequestID: 11, RunID: 101, JobID: "job-11"}},
		Statistics: &Statistics{TotalAssignedJobs: 1}}); err != nil {
		t.Fatalf("launch pool: %v", err)
	}

	members, err := a.PoolRunners(t.Context(), tiers[0].Label)
	if err != nil || len(members) != 1 {
		t.Fatalf("pool members = %+v, err %v", members, err)
	}

	retiring := members[0]

	// ITS JOB FINISHES, AND ITS DEREGISTRATION FAILS: it is retiring, still charged.
	if err := l.handle(t.Context(), &Message{MessageID: 2,
		Completed: []dispatch.Job{{RequestID: 11, RunID: 101, JobID: "job-11",
			RunnerName: retiring.RunnerName, Result: "Succeeded"}},
		Statistics: &Statistics{TotalAssignedJobs: 0}}); err != nil {
		t.Fatalf("completion: %v", err)
	}

	// ANOTHER JOB WAITS, AND THE RETIREMENT STAYS PENDING ACROSS RECONCILIATIONS.
	for pass := range 3 {
		if err := l.reconcilePool(t.Context(), 1); err != nil {
			t.Fatalf("reconcile %d: %v", pass, err)
		}

		members, err = a.PoolRunners(t.Context(), tiers[0].Label)
		if err != nil {
			t.Fatalf("PoolRunners: %v", err)
		}

		statuses := map[string]int{}
		for _, m := range members {
			statuses[m.Status]++
		}

		if len(members) != 2 || statuses[alloc.PoolRunnerRetiring] != 1 {
			t.Fatalf("after reconciliation %d the pool is %+v; want the retiring member and one runner "+
				"bought for the waiting job", pass, members)
		}

		lease, err := a.Lease(t.Context(), retiring.LeaseID)
		if err != nil || lease.Phase == alloc.PhaseDone || lease.Phase == alloc.PhaseFailed {
			t.Fatalf("after reconciliation %d the retiring member's lease is %+v (%v); want it still charged",
				pass, lease, err)
		}
	}
}

// A DIRECT ASSIGNMENT IS LAUNCHED FOR, NOT RELEASED, BESIDE A RETIRING MEMBER (#1199): the message path
// counts what covers its assigned work as the reconciliation does, so a member being retired with no job
// does not cover the new job, and the job's own member is launched for its request.
func TestADirectAssignmentBesideARetiringMemberIsLaunchedFor(t *testing.T) {
	tiers := []config.Tier{tier("billet-4vcpu-a")}
	a := newAllocator(t, alloc.Limits{MaxVCPU: 32, MaxMemory: 256 * config.GiB}, tiers)
	registry := &fakeRunnerRegistry{err: errors.New("github unavailable")}
	l := NewListener(a, tiers[0].Label, &fakeSession{}, WithRunner(&fakeRunner{}), WithRunnerRegistry(registry))

	if err := l.refillEscrow(t.Context()); err != nil {
		t.Fatalf("refill escrow: %v", err)
	}

	if err := l.handle(t.Context(), &Message{MessageID: 1,
		Assigned:   []dispatch.Job{{RequestID: 11, RunID: 101, JobID: "job-11"}},
		Statistics: &Statistics{TotalAssignedJobs: 1}}); err != nil {
		t.Fatalf("launch pool: %v", err)
	}

	members, err := a.PoolRunners(t.Context(), tiers[0].Label)
	if err != nil || len(members) != 1 {
		t.Fatalf("pool members = %+v, err %v", members, err)
	}

	if err := l.handle(t.Context(), &Message{MessageID: 2,
		Completed: []dispatch.Job{{RequestID: 11, RunID: 101, JobID: "job-11",
			RunnerName: members[0].RunnerName, Result: "Succeeded"}},
		Statistics: &Statistics{TotalAssignedJobs: 0}}); err != nil {
		t.Fatalf("completion: %v", err)
	}

	if err := l.handle(t.Context(), &Message{MessageID: 3,
		Assigned:   []dispatch.Job{{RequestID: 12, RunID: 102, JobID: "job-12"}},
		Statistics: &Statistics{TotalAssignedJobs: 1}}); err != nil {
		t.Fatalf("the second assignment: %v", err)
	}

	members, err = a.PoolRunners(t.Context(), tiers[0].Label)
	if err != nil {
		t.Fatalf("PoolRunners: %v", err)
	}

	launchedFor := false
	for _, m := range members {
		if m.Status != alloc.PoolRunnerRetiring && m.LaunchRequestID == 12 {
			launchedFor = true
		}
	}

	if len(members) != 2 || !launchedFor {
		t.Fatalf("the pool is %+v; want the retiring member and one launched for request 12", members)
	}
}
