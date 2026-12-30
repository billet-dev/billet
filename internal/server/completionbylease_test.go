package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/state"
)

// deliversAs is one message of a job's end, handled and then left to the cleanup loop.
func (s *completionStates) deliversAs(t *testing.T, message int64, job dispatch.Job) {
	t.Helper()

	if err := s.l.handle(t.Context(), &Message{MessageID: message, Completed: []dispatch.Job{job},
		Statistics: &Statistics{}}); err != nil {
		t.Fatalf("handle message %d: %v", message, err)
	}
	s.settle(t)
}

// replaced ends a lease and gives its request to another, as GitHub's numbering can.
func (s *completionStates) replaced(t *testing.T, lease *alloc.Lease) *alloc.Lease {
	t.Helper()

	s.end(t, lease)

	return s.open(t, s.own, "host-2", statesRequest)
}

// THE LEASE IS WRITTEN DOWN BEFORE ANYTHING IS ASKED, so wherever a restart cuts in, the completion goes
// on with that lease. Its request is another job's by then.
func TestARestartNeverLooksARequestUpAgain(t *testing.T) {
	t.Parallel()

	refused := errors.New("no answer")
	for _, tc := range []struct {
		name string
		stop func(s *completionStates)
		// asked is whether the destroy went out before the restart.
		asked bool
	}{
		{"before github answered", func(s *completionStates) { s.registry.err = refused }, false},
		{"after its yes and an unanswered destroy", func(s *completionStates) { s.answer = refused }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			lease := s.open(t, s.own, "host-1", statesRequest)
			tc.stop(s)
			job := finishedJob(lease, "Succeeded")
			job.CompletionID = 5
			if _, err := s.l.recordCompletion(t.Context(), job); err != nil {
				t.Fatal(err)
			}
			s.l.complete(t.Context(), job)
			if got := s.owed(t); got == nil || got.LeaseID != lease.ID || got.LeaseNode != "host-1" {
				t.Fatalf("recorded %+v, want its runner's lease", got)
			}
			if (len(s.asked) == 1) != tc.asked {
				t.Fatalf("sent %q before the restart, want one %t", s.asked, tc.asked)
			}

			s.restart(t)
			s.registry.err, s.answer, s.registry.names = nil, nil, nil
			before := len(s.asked)
			newer := s.replaced(t, lease)
			s.settle(t)

			// THE NODE THE LEASE NAMED IS STILL TOLD, since it can count the job as running, and is told of
			// that lease alone.
			s.want(t, "after the restart", s.asked, false, newer)
			again := s.asked[before:]
			if len(again) != 1 || !strings.HasPrefix(again[0], endOf(lease.ID, "host-1", alloc.PhaseDone, "Succeeded")) {
				t.Errorf("sent %q after the restart, want one of lease %s to its node", again, lease.ID)
			}
			if slices.ContainsFunc(s.registry.names, func(name string) bool { return name != job.RunnerName }) {
				t.Errorf("GitHub was asked to remove %q, want %s alone", s.registry.names, job.RunnerName)
			}
		})
	}
}

// lateNode is a node that takes a destroy only when it is told to, and ends whatever has its request
// by then.
type lateNode struct {
	*completionStates

	queued  []int64
	running map[int64]string
	// bound is each destroy sent to one lease's own node, which the plane orders with its launches.
	bound []string
}

func (n *lateNode) Destroy(_ context.Context, request int64) error {
	n.queued = append(n.queued, request)

	return nil
}

func (n *lateNode) DestroyCompleted(ctx context.Context, request int64, _ string, _ dispatch.CacheAuthority) error {
	return n.Destroy(ctx, request)
}

func (n *lateNode) DestroyCompletedBound(_ context.Context, _ int64, _, leaseID, node string, _ int64,
	_ alloc.Phase, _ dispatch.CacheAuthority,
) error {
	n.bound = append(n.bound, leaseID+" on "+node)

	return nil
}

func (n *lateNode) takesWhatItWasSent() {
	for _, request := range n.queued {
		delete(n.running, request)
	}
	n.queued = nil
}

// NOTHING GOES OUT BY THE REQUEST ALONE FOR A LEASE THAT IS OVER, since a node that takes it late can
// run another job with it by then. Its own node is still asked, by name, where it is known.
func TestALeaseThatIsOverIsAskedOfItsOwnNodeOrNone(t *testing.T) {
	t.Parallel()

	for name, ends := range map[string]func(t *testing.T, s *completionStates, lease *alloc.Lease){
		"a retirement": func(t *testing.T, s *completionStates, lease *alloc.Lease) {
			t.Helper()

			member, err := s.a.PoolRunnerByLease(t.Context(), lease.ID)
			if err != nil {
				t.Fatal(err)
			}
			s.end(t, lease)
			s.l.retireMember(t.Context(), member, alloc.PhaseDone)
			if got := s.registry.names; len(got) != 1 || got[0] != provider.InstanceName(lease.ID) {
				t.Errorf("GitHub was asked to remove %q, want that runner", got)
			}
			if _, err := s.a.PoolRunnerByLease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
				t.Errorf("its row is still there to be retired: %v", err)
			}
		},
		"a completion naming its runner": func(t *testing.T, s *completionStates, lease *alloc.Lease) {
			t.Helper()

			s.end(t, lease)
			s.delivers(t, finishedJob(lease, "Succeeded"))
		},
		"a completion of a lease held here": func(t *testing.T, s *completionStates, lease *alloc.Lease) {
			t.Helper()

			s.holds(lease)
			s.end(t, lease)
			s.delivers(t, finishedJob(lease, "Succeeded"))
		},
		"a completion of a lease held here from before it was placed": func(t *testing.T, s *completionStates,
			lease *alloc.Lease,
		) {
			t.Helper()

			unplaced := *lease
			unplaced.Node = ""
			s.holds(&unplaced)
			s.end(t, lease)
			s.delivers(t, finishedJob(lease, "Succeeded"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			node := &lateNode{completionStates: s, running: map[int64]string{}}
			s.l.runner = node
			lease := s.open(t, s.own, "host-1", statesRequest)
			s.journal(t, lease, "")
			ends(t, s, lease)

			newer := s.open(t, s.own, "host-1", statesRequest)
			node.running[statesRequest] = newer.ID
			var want []string
			if name == "a completion of a lease held here" {
				want = []string{lease.ID + " on host-1"}
			}
			if !slices.Equal(node.bound, want) {
				t.Errorf("asked %q, want %q", node.bound, want)
			}
			node.takesWhatItWasSent()
			if node.running[statesRequest] != newer.ID {
				t.Error("the new job's machine was ended by a command sent for the lease before it")
			}
		})
	}
}

// A LEASE PLACED SINCE IT WAS KEPT IS ENDED ON ITS NODE, AT THE EPOCH IN HAND: at the ledger's newer one
// a quarantine's room would be given back as an ordinary release. One that cannot be read is not guessed
// at, and the copy it was asked for is left as it was.
func TestAPlacedLeaseKeepsItsOwnEpoch(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	held := *lease
	held.Node, held.Epoch = "", lease.Epoch-1

	got, err := s.l.placed(t.Context(), &held)
	if err != nil || got.Node != "host-1" || got.Epoch != held.Epoch {
		t.Errorf("placed %+v, %v, want host-1 at epoch %d", got, err, held.Epoch)
	}
	if held.Node != "" {
		t.Errorf("the lease it was asked for now names %q", held.Node)
	}

	stopped, stop := context.WithCancel(t.Context())
	stop()
	if got, err := s.l.placed(stopped, &held); !errors.Is(err, context.Canceled) || got != nil {
		t.Errorf("with the ledger unread: %+v, %v", got, err)
	}
}

// A FORCE OF A LEASE THAT IS OVER BY THEN SUCCEEDED: nothing of it is charged.
func TestAForceOfALeaseThatEndedIsDone(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	unplaced := *lease
	unplaced.Node = ""
	s.holds(&unplaced)
	f := &forceFixture{a: s.a, db: s.db, l: s.l, tier: s.own}
	recorded := f.request(t, targetFor(lease, s.own, statesRequest))
	s.end(t, lease)
	s.l.forceDestroy(t.Context())

	targets, err := s.a.ForceTargets(t.Context(), recorded.Generation)
	if err != nil || len(targets) != 1 || targets[0].State != state.ForceTargetDestroyed {
		t.Errorf("the force is recorded as %+v, %v", targets, err)
	}
	if len(s.asked) != 0 {
		t.Errorf("sent %q for a lease that is over and names no node", s.asked)
	}
}

// due makes everything kept ready to be tried again.
func (s *completionStates) due() {
	for _, entry := range s.l.cleanup {
		entry.at = time.Time{}
	}
}

// NOTHING IS SENT WHILE ANOTHER LEASE WITH THE REQUEST COULD BE ON THE SAME NODE: one that names none yet
// could be on any, and with the others unread nobody knows.
func TestADestroyIsWithheldWhileAnotherMayBeOnItsNode(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	finished := s.open(t, s.own, "host-1", statesRequest)
	unplaced := s.open(t, s.own, "host-2", statesRequest)
	if err := execAll(s.db, "UPDATE leases SET node = NULL, target_node = NULL WHERE id = '"+unplaced.ID+"'"); err != nil {
		t.Fatal(err)
	}
	job := finishedJob(finished, "Succeeded")

	err := s.l.endCompute(t.Context(), job, finished, alloc.PhaseDone, dispatch.CacheAuthority{})
	if !errors.Is(err, errSharedRequest) || len(s.asked) != 0 {
		t.Errorf("beside one on no known node: sent %q, %v", s.asked, err)
	}

	s.end(t, unplaced)
	unread, cancel := context.WithCancel(t.Context())
	cancel()
	err = s.l.endCompute(unread, job, finished, alloc.PhaseDone, dispatch.CacheAuthority{})
	if err == nil || len(s.asked) != 0 {
		t.Errorf("with the others unread: sent %q, %v", s.asked, err)
	}

	err = s.l.endCompute(t.Context(), job, finished, alloc.PhaseDone, dispatch.CacheAuthority{})
	if err != nil || len(s.asked) != 1 {
		t.Errorf("alone with the request: sent %q, %v", s.asked, err)
	}
}
