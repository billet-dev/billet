package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/state"
)

const statesRequest = 77

var errUnacknowledged = errors.New("the acknowledgement was lost")

// completionStates is a deployment of two tiers and two hosts, whose own tier's listener holds
// nothing: what a completion may end is what its ledger says.
type completionStates struct {
	db       *state.DB
	a        *alloc.Allocator
	l        *Listener
	registry *fakeRunnerRegistry
	own      string
	other    string
	opened   int64
	log      bytes.Buffer
	now      time.Time

	// asked is each destroy sent, and answer what the node says to one, or answers to one lease's.
	mu      sync.Mutex
	asked   []string
	answer  error
	answers map[string]error
	// results is the result each destroy by request alone was sent with.
	results []string
	// finishing is the lease a test's callbacks ask the ledger about.
	finishing string
	// during runs while a destroy is out.
	during func()
	// unacknowledged fails each acknowledgement, which is what has GitHub deliver a message again.
	unacknowledged bool
	// acknowledged counts the messages GitHub was told are dealt with.
	acknowledged int
}

func (s *completionStates) Launch(context.Context, *alloc.Lease, dispatch.Job) error { return nil }

func (s *completionStates) Destroy(_ context.Context, request int64) error {
	s.record(fmt.Sprintf("request %d alone", request))
	if s.during != nil {
		s.during()
	}

	return s.answer
}

func (s *completionStates) DestroyCompleted(ctx context.Context, request int64, result string,
	_ dispatch.CacheAuthority,
) error {
	s.mu.Lock()
	s.results = append(s.results, result)
	s.mu.Unlock()

	return s.Destroy(ctx, request)
}

func (s *completionStates) DestroyCompletedBound(ctx context.Context, request int64, result, leaseID, node string,
	epoch int64, outcome alloc.Phase, _ dispatch.CacheAuthority,
) error {
	asked := endOf(leaseID, node, outcome, result)
	// THE COMMAND'S OWN REQUEST AND FENCE, which the node finds the machine and refuses a stale ask by.
	if lease, err := s.a.Lease(ctx, leaseID); err != nil || lease.RequestID != request || lease.Epoch != epoch {
		asked += fmt.Sprintf(" for request %d at epoch %d, not %+v, %v", request, epoch, lease, err)
	}
	s.record(asked)
	if s.during != nil {
		s.during()
	}
	if err, ok := s.answers[leaseID]; ok {
		return err
	}

	return s.answer
}

func (s *completionStates) record(asked string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.asked = append(s.asked, asked)
}

func endOf(leaseID, node string, outcome alloc.Phase, result string) string {
	return fmt.Sprintf("%s on %s as %s with %q", leaseID, node, outcome, result)
}

func newCompletionStates(t *testing.T) *completionStates {
	t.Helper()

	tiers := []config.Tier{tier("billet-4vcpu-own"), tier("billet-4vcpu-other")}
	s := &completionStates{db: openState(t), own: tiers[0].Label, other: tiers[1].Label,
		registry: &fakeRunnerRegistry{busy: map[string]bool{}}, now: time.Now()}

	a, err := alloc.New(s.db, alloc.Limits{MaxVCPU: 64, MaxMemory: 512 * config.GiB}, tiers)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}
	for _, host := range []string{"host-1", "host-2"} {
		if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{Name: host,
			Provider: config.ProviderFirecracker, VCPU: 64, Memory: 512 * config.GiB}); err != nil {
			t.Fatal(err)
		}
	}
	s.a = a
	s.restart(t)

	return s
}

// restart replaces the listener with one that has just started over the same ledger.
func (s *completionStates) restart(t *testing.T) {
	t.Helper()

	s.l = NewListener(s.a, s.own, &fakeSession{onDelete: func(int64) error {
		if s.unacknowledged {
			return errUnacknowledged
		}
		s.acknowledged++

		return nil
	}}, WithRunner(s), WithRunnerRegistry(s.registry),
		WithCompletionStore(s.db), WithCleanupRetryPacing(0, 0),
		WithClock(func() time.Time { return s.now }))
	s.l.log = slog.New(slog.NewTextHandler(&s.log, nil))
	s.l.backgroundLaunches = true

	if err := s.l.restoreCompletions(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// open is an open lease of a tier on a host, with the request whatever other lease has it, which
// only the ledger of an older release can hold.
func (s *completionStates) open(t *testing.T, label, host string, request int64) *alloc.Lease {
	t.Helper()

	lease, err := s.a.Reserve(t.Context(), label)
	if err != nil {
		t.Fatal(err)
	}
	s.opened++
	if err := s.a.Assign(t.Context(), lease.ID, lease.Epoch, 9000+s.opened, 9000+s.opened); err != nil {
		t.Fatal(err)
	}
	if err := s.a.Bind(t.Context(), lease.ID, lease.Epoch, lease.TargetNode); err != nil {
		t.Fatal(err)
	}
	if err := execAll(s.db, fmt.Sprintf(
		`UPDATE leases SET request_id = %d, node = '%s', target_node = '%s' WHERE id = '%s'`,
		request, host, host, lease.ID)); err != nil {
		t.Fatal(err)
	}

	read, err := s.a.Lease(t.Context(), lease.ID)
	if err != nil || read.Node != host || read.RequestID != request {
		t.Fatalf("the lease reads %+v, %v", read, err)
	}

	return read
}

func (s *completionStates) end(t *testing.T, lease *alloc.Lease) {
	t.Helper()

	if err := s.a.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseDone); err != nil {
		t.Fatal(err)
	}
}

// job is the finished job the completion is of, naming the runner of a lease or none.
func finishedJob(on *alloc.Lease, result string) dispatch.Job {
	job := dispatch.Job{RequestID: statesRequest, RunID: 7, JobID: "job-77", Result: result}
	if on != nil {
		job.RunnerName = provider.InstanceName(on.ID)
		job.FinishedAt = time.Now()
	}

	return job
}

// delivers has GitHub's message of the completion handled, and settle has the cleanup loop pass.
func (s *completionStates) delivers(t *testing.T, job dispatch.Job) {
	t.Helper()

	if err := s.l.handle(t.Context(), &Message{MessageID: 5, Completed: []dispatch.Job{job},
		Statistics: &Statistics{}}); s.unacknowledged != errors.Is(err, errUnacknowledged) ||
		(err != nil && !s.unacknowledged) {
		t.Fatalf("handle the completion: %v", err)
	}
	s.settle(t)
}

func (s *completionStates) settle(t *testing.T) {
	t.Helper()

	for range 3 {
		s.l.retryCleanup(t.Context())
		s.l.attempts.Wait()
	}
}

// owed is the completion the ledger still holds as an obligation, nil for none.
func (s *completionStates) owed(t *testing.T) *state.PendingCompletion {
	t.Helper()

	rows, err := s.db.PendingCompletions(t.Context(), s.own)
	if err != nil {
		t.Fatal(err)
	}
	for i := range rows {
		if rows[i].RequestID == statesRequest && !rows[i].Retired {
			return &rows[i]
		}
	}

	return nil
}

// want is what became of a completion: each destroy sent, whether it is still owed, and which of
// the leases are still open.
func (s *completionStates) want(t *testing.T, when string, asked []string, owed bool, open ...*alloc.Lease) {
	t.Helper()

	if !slices.Equal(s.asked, asked) {
		t.Errorf("%s: sent %q, want %q", when, s.asked, asked)
	}
	if got := s.owed(t); (got != nil) != owed {
		t.Errorf("%s: owed %+v, want owed %t", when, got, owed)
	}
	s.l.mu.Lock()
	entry := underNumber(s.l, statesRequest)
	s.l.mu.Unlock()
	if (entry != nil) != owed {
		t.Errorf("%s: the cleanup loop has %+v, want it kept %t", when, entry, owed)
	}

	left, err := s.a.OpenLeasesOfRequest(t.Context(), statesRequest)
	if err != nil {
		t.Fatal(err)
	}
	var got, wanted []string
	for i := range left {
		got = append(got, left[i].ID)
	}
	for _, lease := range open {
		wanted = append(wanted, lease.ID)
	}
	slices.Sort(wanted)
	if !slices.Equal(got, wanted) {
		t.Errorf("%s: open leases %q, want %q", when, got, wanted)
	}
}

func (s *completionStates) said(t *testing.T, words ...string) {
	t.Helper()

	for _, word := range words {
		if !strings.Contains(s.log.String(), word) {
			t.Errorf("the log does not say %q:\n%s", word, s.log.String())
		}
	}
}

// GITHUB IS ASKED ONCE FOR A RESTORED ONE TOO, on the cleanup loop and at a stop: a second removal could
// find the name given to another runner.
func TestARestoredCompletionsRunnerIsRemovedOnce(t *testing.T) {
	t.Parallel()

	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop=%t", stop), func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			lease := s.open(t, s.own, "host-1", statesRequest)
			job := finishedJob(lease, "Succeeded")
			job.CompletionID = 5
			if _, err := s.l.recordCompletion(t.Context(), job); err != nil {
				t.Fatal(err)
			}
			s.restart(t)
			if stop {
				s.l.releaseAll(t.Context(), s.l.destroyAll(t.Context(), false, nil))
			} else {
				s.settle(t)
			}

			s.want(t, "after it", []string{endOf(lease.ID, "host-1", alloc.PhaseDone, "Succeeded")}, false)
			if !slices.Equal(s.registry.names, []string{provider.InstanceName(lease.ID)}) {
				t.Errorf("GitHub was asked to remove %q, want this lease's runner, once", s.registry.names)
			}
		})
	}
}

// A NAMED LEASE THAT CANNOT BE READ REFUSES THE MESSAGE: recorded with no lease, a restart would look for
// one again when the runner's own can be over.
func TestACompletionWhoseLeaseIsUnreadIsNotRecorded(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	job := finishedJob(s.open(t, s.own, "host-1", statesRequest), "Succeeded")
	job.CompletionID = 5
	if err := execAll(s.db, `ALTER TABLE leases RENAME TO leases_away`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.l.recordCompletion(t.Context(), job); err == nil {
		t.Error("recorded with its lease unread")
	}
	if got := s.owed(t); got != nil {
		t.Errorf("recorded %+v", got)
	}
}

// A RETIRED RUNNER WHOSE MACHINE IS PROVED GONE sends nothing where another lease has its request: the
// plane would find that one's machine by it.
func TestAGoneMembersRetirementLeavesTheRequestsOtherLease(t *testing.T) {
	t.Parallel()

	for _, beside := range []bool{true, false} {
		t.Run(fmt.Sprintf("beside=%t", beside), func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			gone := s.open(t, s.own, "host-1", statesRequest)
			s.journal(t, gone, "")
			var left []*alloc.Lease
			if beside {
				left = append(left, s.open(t, s.own, "host-2", statesRequest))
			}
			if err := s.a.RetirePoolRunner(t.Context(), gone.ID); err != nil {
				t.Fatal(err)
			}
			member, err := s.a.PoolRunnerByLease(t.Context(), gone.ID)
			if err != nil {
				t.Fatal(err)
			}
			s.l.provedGone(gone.ID)
			s.l.retirePoolMember(t.Context(), member)

			if sent := len(s.asked) != 0; sent == beside {
				t.Errorf("sent %q", s.asked)
			}
			s.asked = nil
			s.want(t, "after it", nil, false, left...)
		})
	}
}

// A NAMED LEASE'S REFUSAL KEEPS IT, since the completion is certainly its own.
func TestABusyRunnerTheCompletionNamedIsAskedAgain(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	name := provider.InstanceName(lease.ID)
	s.registry.busy[name] = true

	s.delivers(t, finishedJob(lease, "Succeeded"))
	s.want(t, "while it is busy", nil, true, lease)

	delete(s.registry.busy, name)
	s.settle(t)
	s.want(t, "once it is not", []string{endOf(lease.ID, "host-1", alloc.PhaseDone, "Succeeded")}, false)
}

// COULD NOT TELL KEEPS THE COMPLETION AND DESTROYS NOTHING, whether GitHub or the ledger gave no
// answer, across a restart too, which asks about the lease written down and looks up no other.
func TestACompletionWhoseLeaseCannotBeToldIsKept(t *testing.T) {
	t.Parallel()

	t.Run("github", func(t *testing.T) {
		t.Parallel()

		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.registry.err = errors.New("github did not answer")

		s.delivers(t, finishedJob(lease, "Succeeded"))
		s.want(t, "with no answer", nil, true, lease)
		if got := s.owed(t); got != nil && got.LeaseID != lease.ID {
			t.Errorf("recorded %+v, want its runner's lease", got)
		}

		s.restart(t)
		s.registry.err = nil
		s.settle(t)
		s.want(t, "with one", []string{endOf(lease.ID, "host-1", alloc.PhaseDone, "Succeeded")}, false)
	})

	t.Run("ledger", func(t *testing.T) {
		t.Parallel()

		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		job := finishedJob(lease, "Succeeded")
		job.CompletionID = 5
		if _, err := s.l.recordCompletion(t.Context(), job); err != nil {
			t.Fatal(err)
		}
		if err := execAll(s.db, `ALTER TABLE leases RENAME TO leases_away`); err != nil {
			t.Fatal(err)
		}
		s.l.complete(t.Context(), job)
		if len(s.asked) != 0 || len(s.registry.names) != 0 {
			t.Errorf("sent %q and removed %q with the ledger unread", s.asked, s.registry.names)
		}
		if err := execAll(s.db, `ALTER TABLE leases_away RENAME TO leases`); err != nil {
			t.Fatal(err)
		}
		s.want(t, "with the ledger unread", nil, true, lease)

		s.settle(t)
		s.want(t, "with it read", []string{endOf(lease.ID, "host-1", alloc.PhaseDone, "Succeeded")}, false)
	})
}

// A COMPLETION THAT NAMES ITS RUNNER ENDS THAT RUNNER'S LEASE, recorded with its node. Another lease
// with the request on another node is no obstacle; on the same one, where only the request tells
// the machines apart, the destroy waits until that lease is over.
func TestANamedCompletionEndsItsOwnLease(t *testing.T) {
	t.Parallel()

	for _, beside := range []string{"", "host-2", "host-1"} {
		t.Run("beside="+beside, func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			lease := s.open(t, s.own, "host-1", statesRequest)
			var left []*alloc.Lease
			if beside != "" {
				left = append(left, s.open(t, s.other, beside, statesRequest))
			}
			end := []string{endOf(lease.ID, "host-1", alloc.PhaseDone, "Succeeded")}

			s.delivers(t, finishedJob(lease, "Succeeded"))
			if beside != "host-1" {
				s.want(t, "after it", end, false, left...)

				return
			}

			s.want(t, "with the other on its node", nil, true, lease, left[0])
			s.said(t, left[0].ID)
			if got := s.owed(t); got != nil && (got.LeaseID != lease.ID || got.LeaseNode != "host-1") {
				t.Errorf("recorded for %q on %q, want its own lease and node", got.LeaseID, got.LeaseNode)
			}

			s.restart(t)
			s.end(t, left[0])
			s.settle(t)
			s.want(t, "once the other is over", end, false)
		})
	}
}

// ONE WHOSE NAMED LEASE IS OVER ENDS NOTHING, though another lease has its request by now, and a
// restart, which no longer knows its runner's name, does not go looking by the request.
func TestANamedCompletionOfAnEndedLeaseFindsNoOther(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	ended := s.open(t, s.own, "host-1", statesRequest)
	s.end(t, ended)
	newer := s.open(t, s.own, "host-2", statesRequest)

	job := finishedJob(ended, "Succeeded")
	job.CompletionID = 5
	if _, err := s.l.recordCompletion(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if s.owed(t) == nil {
		t.Fatal("nothing was recorded, so a restart has nothing to restore")
	}

	s.restart(t)
	s.settle(t)
	s.want(t, "after a restart", nil, false, newer)

	s.delivers(t, job)
	s.want(t, "after a redelivery", nil, false, newer)
}

// ZERO IS NO REQUEST. GitHub.com sends it for every job, so a completion that carries nothing else
// is refused, whatever old lease has it.
func TestACompletionOfRequestZeroFindsNoLease(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	old := s.open(t, s.own, "host-1", 0)

	if open, err := s.a.OpenLeasesOfRequest(t.Context(), 0); err != nil || len(open) != 0 {
		t.Errorf("request zero has %+v, %v, want no lease", open, err)
	}

	err := s.l.handle(t.Context(), &Message{MessageID: 5, Completed: []dispatch.Job{{Result: "Succeeded"}},
		Statistics: &Statistics{}})
	if !errors.Is(err, errQuarantinableCompletion) {
		t.Errorf("the message was answered %v, want it refused as a completion of nothing known", err)
	}
	s.settle(t)
	if len(s.asked) != 0 {
		t.Errorf("sent %q for no request at all", s.asked)
	}
	if _, err := s.a.Lease(t.Context(), old.ID); err != nil {
		t.Errorf("the old lease was ended: %v", err)
	}
}

// A HELD LEASE'S COMPLETION IS RECORDED WITH THE NODE THE LEDGER NAMES, since the listener's copy is
// from before the launch, and a restart asks the node on record.
func TestACompletionIsRecordedWithTheNodeOfAHeldLease(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-2", statesRequest)
	unplaced := *lease
	unplaced.Node = ""
	s.l.running[statesRequest] = &unplaced

	job := finishedJob(lease, "Succeeded")
	job.CompletionID = 5
	if _, err := s.l.recordCompletion(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if got := s.owed(t); got == nil || got.LeaseID != lease.ID || got.LeaseNode != "host-2" {
		t.Errorf("recorded %+v, want the lease on host-2", got)
	}

	s.l.complete(t.Context(), job)
	s.want(t, "after it", []string{endOf(lease.ID, "host-2", alloc.PhaseDone, "Succeeded")}, false)
}

// A FORCE ENDS THE LEASE THE OPERATOR NAMED, and closes no other with its request.
func TestAForceNamesItsLease(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		beside string
		held   bool
		ends   bool
	}{
		{"alone", "", false, true},
		{"beside another node's", "host-2", false, true},
		{"beside its own node's", "host-1", false, false},
		{"beside one this listener holds", "host-2", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			forced := s.open(t, s.own, "host-1", statesRequest)
			var left []*alloc.Lease
			if tc.beside != "" {
				left = append(left, s.open(t, s.own, tc.beside, statesRequest))
			}
			if tc.held {
				s.l.running[statesRequest] = left[0]
			}

			f := &forceFixture{a: s.a, db: s.db, l: s.l, tier: s.own}
			recorded := f.request(t, targetFor(forced, s.own, statesRequest))
			s.l.forceDestroy(t.Context())

			var want []string
			wantState := state.ForceTargetFailed
			if tc.ends {
				want = []string{endOf(forced.ID, "host-1", alloc.PhaseFailed, "")}
				wantState = state.ForceTargetDestroyed
			} else {
				left = append(left, forced)
			}
			s.want(t, "after the force", want, false, left...)

			targets, err := s.a.ForceTargets(t.Context(), recorded.Generation)
			if err != nil || len(targets) != 1 || targets[0].State != wantState {
				t.Errorf("the force is recorded as %+v, %v, want %s", targets, err, wantState)
			}
			if tc.held && s.l.running[statesRequest] == nil {
				t.Error("the lease with the same request is renewed no more")
			}
		})
	}
}

// A RETIREMENT LEAVES THE DESTROY TO A COMPLETION THAT CAME WHILE GITHUB WAS ASKED, whose result says
// what the job's caches may publish.
func TestARetirementLeavesTheDestroyToTheCompletion(t *testing.T) {
	t.Parallel()

	for _, came := range []bool{true, false} {
		t.Run(fmt.Sprintf("came=%t", came), func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			lease := s.open(t, s.own, "host-1", statesRequest)
			name := provider.InstanceName(lease.ID)
			if err := s.a.RegisterPoolRunner(t.Context(), alloc.PoolRunner{LeaseID: lease.ID, Tier: s.own,
				LaunchRequestID: statesRequest, RunnerName: name}); err != nil {
				t.Fatal(err)
			}
			if err := s.a.RetirePoolRunner(t.Context(), lease.ID); err != nil {
				t.Fatal(err)
			}
			member, err := s.a.PoolRunnerByLease(t.Context(), lease.ID)
			if err != nil {
				t.Fatal(err)
			}

			if !came {
				s.l.retirePoolMember(t.Context(), member)
				s.want(t, "with no completion", []string{endOf(lease.ID, "host-1", alloc.PhaseDone, "")}, false)

				return
			}

			job := finishedJob(lease, "Succeeded")
			job.CompletionID = 5
			if err := s.l.restorePoolLease(t.Context(), member); err != nil {
				t.Fatal(err)
			}
			if _, err := s.l.recordCompletion(t.Context(), job); err != nil {
				t.Fatal(err)
			}
			if !s.l.parkCompletion(t.Context(), job) {
				t.Fatal("the completion was not parked")
			}
			s.l.retirePoolMember(t.Context(), member)
			s.want(t, "after the retirement", nil, true, lease)

			s.settle(t)
			s.want(t, "after the completion", []string{endOf(lease.ID, "host-1", alloc.PhaseDone, "Succeeded")}, false)
		})
	}
}

// A COUNT FROM BEFORE THE NEWEST MESSAGE RETIRES NO RUNNER, since that message may have assigned the
// job one of them is for. They are named once if no count comes, and go with the next one.
func TestAStaleCountRetiresNoSurplusRunner(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	if err := s.a.RegisterPoolRunner(t.Context(), alloc.PoolRunner{LeaseID: lease.ID, Tier: s.own,
		LaunchRequestID: statesRequest, RunnerName: provider.InstanceName(lease.ID)}); err != nil {
		t.Fatal(err)
	}

	const named = "runners past the count"
	pass := func(when string, lines int) {
		t.Helper()

		if err := s.l.reconcilePool(t.Context(), 0); err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(s.log.String(), named); got != lines {
			t.Errorf("%s: named %d times, want %d", when, got, lines)
		}
	}

	s.l.observedStale = true
	pass("at first", 0)
	s.now = s.now.Add(staleSurplusWarning - time.Second)
	pass("before ten minutes", 0)
	s.now = s.now.Add(time.Second)
	pass("at ten minutes", 1)
	s.now = s.now.Add(time.Hour)
	pass("long after", 1)
	s.want(t, "on a stale count", nil, false, lease)

	s.l.observedStale = false
	pass("on a fresh count", 1)
	s.want(t, "on a fresh count", []string{endOf(lease.ID, "host-1", alloc.PhaseDone, "")}, false)
}

// journal records a lease's runner as the launch of its request left it, on a GitHub target.
func (s *completionStates) journal(t *testing.T, lease *alloc.Lease, target string) {
	t.Helper()

	if err := s.a.RegisterPoolRunner(t.Context(), alloc.PoolRunner{LeaseID: lease.ID, Tier: lease.Tier,
		LaunchRequestID: lease.RequestID, RunnerName: provider.InstanceName(lease.ID),
		GitHubTarget: target}); err != nil {
		t.Fatal(err)
	}
}

// starts binds a lease's journaled runner to job-78 of run 8, of the next request.
func (s *completionStates) starts(t *testing.T, lease *alloc.Lease, runnerID int64) {
	t.Helper()

	if _, err := s.a.StartPoolRunner(t.Context(), lease.ID, lease.Tier, runnerID,
		provider.InstanceName(lease.ID), statesRequest+1, 8, "job-78", alloc.JobIdentity{}); err != nil {
		t.Fatal(err)
	}
}

// holds has the listener hold a lease as one it launched.
func (s *completionStates) holds(lease *alloc.Lease) {
	s.l.mu.Lock()
	defer s.l.mu.Unlock()

	s.l.running[lease.RequestID] = lease
}

func (s *completionStates) holding() string {
	s.l.mu.Lock()
	defer s.l.mu.Unlock()

	return leaseIDOf(s.l.running[statesRequest])
}

// A COMPLETION ENDS ITS OWN RUNNER'S LEASE WHERE ANOTHER LEASE HAS ITS REQUEST NOW: the one held with
// the number runs another job, and is neither ended, given back nor let go of.
func TestAReusedRequestLeavesTheLeaseThatHasItNow(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// journaled says the finished runner has a row, over that its lease has ended.
		journaled, over bool
	}{
		{"journaled", true, false},
		{"without a row", false, false},
		{"over", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			finished := s.open(t, s.own, "host-1", statesRequest)
			newer := s.open(t, s.own, "host-2", statesRequest)
			// ONE ROW A REQUEST in a tier, so the newer lease has none beside a finished one's.
			if tc.journaled {
				s.journal(t, finished, "")
			} else {
				s.journal(t, newer, "")
				s.starts(t, newer, 601)
			}
			if tc.over {
				s.end(t, finished)
			}
			s.holds(newer)

			s.delivers(t, finishedJob(finished, "Succeeded"))

			var want []string
			if !tc.over {
				want = []string{endOf(finished.ID, "host-1", alloc.PhaseDone, "Succeeded")}
			}
			s.want(t, "after it", want, false, newer)
			if got := s.holding(); got != newer.ID {
				t.Errorf("the listener holds %q with the request, want the newer lease", got)
			}
			if tc.journaled {
				return
			}
			if row, err := s.a.PoolRunnerByLease(t.Context(), newer.ID); err != nil || row.Status != alloc.PoolRunnerBusy {
				t.Errorf("the newer runner's row reads %+v, %v, want it busy as before", row, err)
			}
		})
	}
}

// ONE KEPT WHILE NOTHING HAD ITS REQUEST asks again when it is retried, since a lease can take the
// number between.
func TestAKeptCompletionLeavesALeaseThatTookItsRequest(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	finished := s.open(t, s.own, "host-1", statesRequest)
	s.journal(t, finished, "")
	s.registry.err = errors.New("github did not answer")
	s.delivers(t, finishedJob(finished, "Succeeded"))
	s.want(t, "with no answer", nil, true, finished)

	newer := s.open(t, s.own, "host-2", statesRequest)
	s.holds(newer)
	s.registry.err = nil
	s.settle(t)
	ended := []string{endOf(finished.ID, "host-1", alloc.PhaseDone, "Succeeded")}
	s.want(t, "with one", ended, false, newer)

	if err := s.l.reconcilePool(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	s.want(t, "after the pool's pass", ended, false, newer)
	if got := s.holding(); got != newer.ID {
		t.Errorf("the listener holds %q with the request, want the newer lease", got)
	}
}

// A RUNNER THE LEDGER COULD NOT MARK KEEPS THE COMPLETION, as its own lease's, until it can.
func TestAReusedRequestsRunnerUnmarkedIsKept(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	finished := s.open(t, s.own, "host-1", statesRequest)
	newer := s.open(t, s.own, "host-2", statesRequest)
	s.journal(t, finished, "")
	s.holds(newer)
	if err := refuseWrites(s.db, "UPDATE", "pool_runners"); err != nil {
		t.Fatal(err)
	}

	s.delivers(t, finishedJob(finished, "Succeeded"))
	s.want(t, "while it cannot", nil, true, finished, newer)
	if s.acknowledged != 1 {
		t.Errorf("GitHub was told of the message %d times, want once whatever the runner's row takes", s.acknowledged)
	}

	if err := allowWrites(s.db, "pool_runners"); err != nil {
		t.Fatal(err)
	}
	s.settle(t)
	s.want(t, "once it can", []string{endOf(finished.ID, "host-1", alloc.PhaseDone, "Succeeded")}, false, newer)
	if got := s.holding(); got != newer.ID {
		t.Errorf("the listener holds %q with the request, want the newer lease", got)
	}
}

// A RUNNER'S ROW THAT CANNOT BE READ IS COULD NOT TELL: nothing is asked of GitHub or a node.
func TestALeaseWhoseRunnerIsUnreadIsKept(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.journal(t, lease, "")
	job := finishedJob(lease, "Succeeded")
	if err := execAll(s.db, `ALTER TABLE pool_runners RENAME TO pool_runners_away`); err != nil {
		t.Fatal(err)
	}
	s.arrives(t, 5, job)
	s.settle(t)
	if len(s.registry.names) != 0 {
		t.Errorf("GitHub was asked to remove %q with the row unread", s.registry.names)
	}
	s.want(t, "with the row unread", nil, true, lease)

	if err := execAll(s.db, `ALTER TABLE pool_runners_away RENAME TO pool_runners`); err != nil {
		t.Fatal(err)
	}
	s.settle(t)
	s.want(t, "with it read", []string{endOf(lease.ID, "host-1", alloc.PhaseDone, "Succeeded")}, false)
}

// A FINISHED RUNNER IS REMOVED FROM THE TARGET IT IS REGISTERED ON, which its row or its lease names, and
// not from the one its tier serves now, which has no such runner and would answer that it is gone.
func TestAFinishedRunnerIsRemovedFromItsOwnTarget(t *testing.T) {
	t.Parallel()

	for _, journaled := range []bool{true, false} {
		t.Run(fmt.Sprintf("journaled=%t", journaled), func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			theirs := &fakeRunnerRegistry{busy: map[string]bool{}}
			s.l.githubTarget = "org-now"
			s.l.registries = func(target string) RunnerRegistry {
				if target == "org-before" {
					return theirs
				}

				return nil
			}
			lease := s.open(t, s.own, "host-1", statesRequest)
			if journaled {
				s.journal(t, lease, "org-before")
			} else if err := execAll(s.db, fmt.Sprintf(
				`UPDATE leases SET github_target = 'org-before' WHERE id = '%s'`, lease.ID)); err != nil {
				t.Fatal(err)
			}

			s.delivers(t, finishedJob(lease, "Succeeded"))
			s.want(t, "once told", []string{endOf(lease.ID, "host-1", alloc.PhaseDone, "Succeeded")}, false)
			if len(s.registry.names) != 0 || !slices.Contains(theirs.names, provider.InstanceName(lease.ID)) {
				t.Errorf("asked this tier's target to remove %q and the runner's own %q",
					s.registry.names, theirs.names)
			}
		})
	}
}

// A LEASE THAT MAY HAVE A MACHINE AND NAMES NO NODE cannot be proved gone by anyone, so it is neither
// asked for by its request alone nor given back.
func TestAnUnplacedLeaseIsKept(t *testing.T) {
	t.Parallel()

	for _, phase := range []alloc.Phase{alloc.PhaseAssigned, alloc.PhaseLaunching} {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			lease := s.open(t, s.own, "host-1", statesRequest)
			if err := execAll(s.db, fmt.Sprintf(`UPDATE leases SET node = NULL, phase = '%s' WHERE id = '%s'`,
				phase, lease.ID)); err != nil {
				t.Fatal(err)
			}

			s.delivers(t, finishedJob(lease, "Succeeded"))
			if phase == alloc.PhaseAssigned {
				s.want(t, "with nothing started", []string{"request 77 alone"}, false)

				return
			}
			s.want(t, "with a machine unplaced", nil, true, lease)
			s.said(t, lease.ID, "billet leases release <lease> --force")
		})
	}
}

// A HELD LEASE THAT ENDED WHILE ANOTHER SHARES ITS NODE IS SETTLED, not asked again until that one ends
// too, and the other's running job keeps its runner's row, across a restart: a retired one has its
// node told to end the machine.
func TestALeaseOverBesideAnotherIsSettledAlone(t *testing.T) {
	t.Parallel()

	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop=%t", stop), func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			lease := s.open(t, s.own, "host-1", statesRequest)
			other := s.open(t, s.own, "host-1", statesRequest)
			s.journal(t, other, "")
			s.starts(t, other, 601)
			if err := execAll(s.db, fmt.Sprintf(`UPDATE leases SET phase = 'busy' WHERE id = '%s'`, other.ID)); err != nil {
				t.Fatal(err)
			}
			s.holds(lease)
			s.delivers(t, finishedJob(lease, "Succeeded"))
			s.want(t, "with both open", nil, true, lease, other)

			s.end(t, lease)
			if stop {
				s.l.releaseAll(t.Context(), s.l.destroyAll(t.Context(), false, nil))
			} else {
				s.settle(t)
			}
			s.want(t, "once its own is over", nil, false, other)
			if got := s.holding(); got != "" {
				t.Errorf("the listener still holds %q", got)
			}

			s.restart(t)
			s.settle(t)
			if err := s.l.reconcilePool(t.Context(), 1); err != nil {
				t.Fatal(err)
			}
			s.want(t, "after a restart", nil, false, other)
			served, err := s.a.ServiceableRunnerLeaseIDs(t.Context(), s.own)
			if err != nil || !slices.Contains(served, other.ID) {
				t.Errorf("a restart would adopt %q, %v, want the other lease's machine", served, err)
			}
			if row, err := s.a.PoolRunnerByLease(t.Context(), other.ID); err != nil || row.Status != alloc.PoolRunnerBusy {
				t.Errorf("the other runner's row reads %+v, %v, want it busy as before", row, err)
			}
		})
	}
}

// A FORCE SENDS NO SECOND DESTROY WHILE A COMPLETION'S IS OUT for the request, and says so.
func TestAForceLeavesADestroyUnderWay(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.l.mu.Lock()
	s.l.destroying[workID(lease.ID)] = true
	s.l.mu.Unlock()

	f := &forceFixture{a: s.a, db: s.db, l: s.l, tier: s.own}
	recorded := f.request(t, targetFor(lease, s.own, statesRequest))
	s.l.forceDestroy(t.Context())

	s.want(t, "while it is out", nil, false, lease)
	targets, err := s.a.ForceTargets(t.Context(), recorded.Generation)
	if err != nil || len(targets) != 1 || targets[0].State != state.ForceTargetFailed ||
		!strings.Contains(fmt.Sprintf("%+v", targets[0]), "is under way") {
		t.Errorf("the force is recorded as %+v, %v, want it failed as under way", targets, err)
	}
}

// A HOLD ON A FINISHED LEASE SURVIVES A RESTART, whose stop leaves it alone.
func TestAHoldOfAFinishedLeaseIsRestored(t *testing.T) {
	t.Parallel()

	for _, held := range []bool{true, false} {
		t.Run(fmt.Sprintf("held=%t", held), func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			lease := s.open(t, s.own, "host-1", statesRequest)
			job := finishedJob(lease, "Failed")
			job.CompletionID = 5
			if _, err := s.l.recordCompletion(t.Context(), job); err != nil {
				t.Fatal(err)
			}
			if held {
				if _, err := s.a.OpenLeaseHold(t.Context(), lease.ID, s.own, time.Now().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
			}

			s.restart(t)
			s.l.mu.Lock()
			entry := underNumber(s.l, statesRequest)
			got := entry != nil && entry.held
			s.l.mu.Unlock()
			if entry == nil || got != held {
				t.Errorf("restored %+v, want it held %t", entry, held)
			}
		})
	}
}

// A FRESH COUNT ENDS THE WAIT, though it leaves a runner past it to retire.
func TestAFreshCountEndsAStaleCountsWait(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	for _, stale := range []bool{true, false, true} {
		if stale {
			s.journal(t, s.open(t, s.own, "host-1", statesRequest), "")
		}
		s.l.observedStale = stale
		if err := s.l.reconcilePool(t.Context(), 0); err != nil {
			t.Fatal(err)
		}
		s.now = s.now.Add(staleSurplusWarning)
	}
	if len(s.asked) != 1 {
		t.Errorf("sent %q, want the one runner the fresh count was past", s.asked)
	}
	if strings.Contains(s.log.String(), "runners past the count") {
		t.Error("named for a wait the fresh count had ended")
	}
}

// THE WAIT FOR A FRESH COUNT STARTS OVER once no runner is past it, so a later one is not named for
// a wait that ended.
func TestAStaleCountsWaitStartsOver(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.journal(t, lease, "")
	pass := func(desired int) {
		t.Helper()

		s.l.observedStale = true
		if err := s.l.reconcilePool(t.Context(), desired); err != nil {
			t.Fatal(err)
		}
	}

	pass(0)
	s.now = s.now.Add(staleSurplusWarning - time.Second)
	pass(1)
	s.now = s.now.Add(time.Minute)
	pass(0)
	if strings.Contains(s.log.String(), "runners past the count") {
		t.Error("named after a wait that had ended")
	}
	for want := 1; want <= 2; want++ {
		s.now = s.now.Add(staleSurplusWarning)
		pass(0)
		if got := strings.Count(s.log.String(), "runners past the count"); got != want {
			t.Errorf("named %d times, want %d: once for each wait", got, want)
		}
		pass(1)
		pass(0)
	}
	s.want(t, "on a stale count", nil, false, lease)
}

// AT A STOP TOO, a kept completion leaves the lease that took its request, held or given to its node.
func TestAStopLeavesALeaseThatTookACompletionsRequest(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	finished := s.open(t, s.own, "host-1", statesRequest)
	s.journal(t, finished, "")
	s.registry.err = errors.New("github did not answer")
	s.delivers(t, finishedJob(finished, "Succeeded"))
	newer := s.open(t, s.own, "host-2", statesRequest)
	s.holds(newer)
	s.registry.err = nil

	s.l.releaseAll(t.Context(), s.l.destroyAll(t.Context(), false, nil))
	s.want(t, "after the stop", []string{endOf(finished.ID, "host-1", alloc.PhaseDone, "Succeeded")}, false, newer)
	if got := s.holding(); got != newer.ID {
		t.Errorf("the listener holds %q with the request, want the newer lease", got)
	}
}

// A TOMBSTONE THE LEDGER REFUSED IS OWED until it is written, by a retry or by a stop, and leaves another
// lease's runner on record.
func TestARefusedTombstoneIsWrittenLater(t *testing.T) {
	t.Parallel()

	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop=%t", stop), func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			over := s.open(t, s.own, "host-1", statesRequest)
			s.end(t, over)
			other := s.open(t, s.own, "host-2", statesRequest)
			s.journal(t, other, "")
			job := finishedJob(over, "Succeeded")
			job.CompletionID = 5
			if _, err := s.l.recordCompletion(t.Context(), job); err != nil {
				t.Fatal(err)
			}
			if err := refuseWrites(s.db, "UPDATE", "pending_completions"); err != nil {
				t.Fatal(err)
			}
			s.l.complete(t.Context(), job)
			s.want(t, "with the tombstone refused", nil, true, other)

			if err := allowWrites(s.db, "pending_completions"); err != nil {
				t.Fatal(err)
			}
			if stop {
				s.l.releaseAll(t.Context(), map[workID]bool{})
				if s.owed(t) != nil {
					t.Error("the stop left the completion owed")
				}
			} else {
				s.settle(t)
				s.want(t, "once it can be written", nil, false, other)
			}
			row, err := s.a.PoolRunnerByLease(t.Context(), other.ID)
			if err != nil || row.Status != alloc.PoolRunnerIdle {
				t.Errorf("the other runner's row reads %+v, %v, want it idle as before", row, err)
			}
		})
	}
}

// A COMPLETION ASKED AGAIN WAITS ITS TURN, and longer each time, so one whose lease
// cannot be read is not read on every pass.
func TestACompletionAskedAgainBacksOff(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.l.retryFirst, s.l.retryMax = time.Minute, time.Hour
	job := finishedJob(lease, "Succeeded")
	job.CompletionID = 5
	if _, err := s.l.recordCompletion(t.Context(), job); err != nil {
		t.Fatal(err)
	}

	if err := execAll(s.db, `ALTER TABLE leases RENAME TO leases_away`); err != nil {
		t.Fatal(err)
	}
	for _, want := range []time.Duration{time.Minute, 2 * time.Minute} {
		s.l.complete(t.Context(), job)
		entry := underNumber(s.l, statesRequest)
		if entry == nil || entry.wait != want || entry.due(time.Now()) {
			t.Fatalf("kept as %+v, want it due in %v", entry, want)
		}
	}
}
