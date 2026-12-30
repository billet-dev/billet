package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
)

// AN ADOPTED MACHINE THAT RUNS ON IS ENDED ON TWO ANSWERS IN A ROW THAT ITS RUNNER IS OVER (#2665), a
// minute apart and of one instance, and on nothing less. Each case tends once and then once more a
// minute after every answer; the machine must go on the tend named and never sooner.
func TestAnAdoptedMachineIsEndedOnTwoAnswersThatItsRunnerIsOver(t *testing.T) {
	t.Parallel()

	over := endAnswer{end: RunnerEndCompleted}
	removed := endAnswer{end: RunnerEndRemoved}
	unknown := endAnswer{}
	failed := endAnswer{err: errors.New("the control plane did not answer")}
	// A FAILURE BESIDE A WORD OF PROOF is a failure.
	contradicted := endAnswer{end: RunnerEndCompleted, err: errors.New("cut short")}

	for name, tc := range map[string]struct {
		answers []endAnswer
		// gone is the tend that ends the machine, counted from one, zero for none.
		gone int
		// replaced is the tend before which the instance is another of the same name.
		replaced int
		// paused says somebody paused it, which its runner's end is no less the end of (#2655).
		paused bool
	}{
		"twice":                               {answers: []endAnswer{over, over}, gone: 2},
		"twice, removed":                      {answers: []endAnswer{removed, removed}, gone: 2},
		"twice, and it is paused":             {answers: []endAnswer{over, over}, gone: 2, paused: true},
		"once":                                {answers: []endAnswer{over}},
		"never":                               {answers: []endAnswer{unknown, unknown, unknown}},
		"a failure between":                   {answers: []endAnswer{over, failed, over, over}, gone: 4},
		"a failure that names a proof":        {answers: []endAnswer{over, contradicted, contradicted}},
		"cannot tell between":                 {answers: []endAnswer{over, unknown, over, over}, gone: 4},
		"another instance between the two":    {answers: []endAnswer{over, over, over}, replaced: 2, gone: 3},
		"cannot tell, and then over and over": {answers: []endAnswer{unknown, over, over}, gone: 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := &fakeProvider{kind: config.ProviderDocker}
			a, host := newAllocatorWithHost(t)
			// A CLOUD'S, whose machine is looked for by its name; on a host it is by the id it was taken over with (#2655).
			if tc.replaced != 0 {
				p.kind = config.ProviderEC2
				a, host = newAllocatorWithEC2Host(t)
			}

			lease := assignedLease(t, a)

			if err := New(a, host, &fakeJIT{setID: 7}, p, nil).Launch(t.Context(), lease, dockerSpec(),
				Job{RequestID: 11, Event: "push"}); err != nil {
				t.Fatalf("Launch: %v", err)
			}

			for _, inst := range p.live {
				inst.Running, inst.Paused = !tc.paused, tc.paused
			}

			jit := &fakeJIT{setID: 7, ends: tc.answers}
			r := New(a, host, jit, p, nil)
			clock := time.Now()
			r.now = func() time.Time { return clock }

			if err := r.Recover(t.Context()); err != nil {
				t.Fatalf("Recover: %v", err)
			}

			instance := provider.InstanceName(lease.ID)

			for tend := 1; tend <= len(tc.answers)+1; tend++ {
				if tend == tc.replaced {
					next := *p.live[instance]
					next.ID += "-again"
					p.live[instance] = &next
				}

				if err := r.Tend(t.Context()); err != nil {
					t.Fatalf("tend %d: %v", tend, err)
				}

				if running, want := len(p.live) == 1, tc.gone == 0 || tend < tc.gone; running != want {
					t.Fatalf("after tend %d the machine runs: %t, want %t", tend, running, want)
				}

				if tend == tc.gone {
					break
				}

				// SOONER THAN A MINUTE IT IS NOT ASKED AGAIN, so no two answers are nearer than that.
				asked := len(jit.endAsks)
				clock = clock.Add(59 * time.Second)

				if err := r.Tend(t.Context()); err != nil {
					t.Fatalf("a tend too soon after %d: %v", tend, err)
				}

				if len(jit.endAsks) != asked || len(p.live) != 1 {
					t.Fatalf("asked again 59 s after an answer")
				}

				clock = clock.Add(time.Second)
			}

			for _, asked := range jit.endAsks {
				if asked != lease.ID {
					t.Errorf("asked about lease %s, want %s", asked, lease.ID)
				}
			}

			_, err := a.Lease(t.Context(), lease.ID)
			if tc.gone == 0 {
				if err != nil {
					t.Errorf("the lease of a machine that runs on: %v", err)
				}

				return
			}

			if !errors.Is(err, alloc.ErrLeaseNotFound) {
				t.Errorf("the lease of a machine proved gone = %v, want it released", err)
			}

			if outcome, err := a.HistoryOutcome(t.Context(), lease.ID); err != nil || outcome != string(alloc.PhaseDone) {
				t.Errorf("its job is recorded %q, %v; want done, since its runner finished", outcome, err)
			}
		})
	}
}

// GITHUB'S BUSY WINS TO THE LAST: the teardown that follows two such answers still withdraws the
// runner first, and a refusal keeps the machine and its lease. And a machine the backend has only been
// asked to stop keeps its lease until the backend proves it stopped.
func TestAMachineWhoseRunnerIsOverIsReleasedOnlyOnTheUsualProofs(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		ensure error
		async  bool
		// destroyed is that the backend was asked to stop it.
		destroyed bool
	}{
		"GitHub refuses the removal":     {ensure: errors.New("the runner is running a job")},
		"the backend has not proved it":  {async: true, destroyed: true},
		"both proved (the control case)": {destroyed: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := &fakeProvider{kind: config.ProviderDocker, asyncTeardown: tc.async}
			a, host := newAllocatorWithHost(t)
			lease := assignedLease(t, a)

			if err := New(a, host, &fakeJIT{setID: 7}, p, nil).Launch(t.Context(), lease, dockerSpec(),
				Job{RequestID: 11, Event: "push"}); err != nil {
				t.Fatalf("Launch: %v", err)
			}

			jit := &durableFakeJIT{ensureErr: tc.ensure, fakeJIT: &fakeJIT{setID: 7,
				ends: []endAnswer{{end: RunnerEndCompleted}, {end: RunnerEndCompleted},
					{end: RunnerEndCompleted}, {end: RunnerEndCompleted}}}}
			r := New(a, host, jit, p, nil)
			clock := time.Now()
			r.now = func() time.Time { return clock }

			if err := r.Recover(t.Context()); err != nil {
				t.Fatalf("Recover: %v", err)
			}

			if err := r.Tend(t.Context()); err != nil {
				t.Fatalf("the first tend: %v", err)
			}

			clock = clock.Add(time.Minute)

			if err := r.Tend(t.Context()); !errors.Is(err, tc.ensure) {
				t.Fatalf("the second tend = %v", err)
			}

			if len(jit.ensureCalls) != 1 {
				t.Errorf("asked %d times for the runner's removal, want once, before the machine", len(jit.ensureCalls))
			}

			if got := len(p.destroyAttempts) > 0; got != tc.destroyed {
				t.Errorf("the backend was asked to stop it: %t, want %t", got, tc.destroyed)
			}

			_, err := a.Lease(t.Context(), lease.ID)
			if released := errors.Is(err, alloc.ErrLeaseNotFound); released != (tc.ensure == nil && !tc.async) {
				t.Fatalf("released %t (%v)", released, err)
			}

			if tc.ensure == nil && !tc.async {
				return
			}

			if tc.ensure != nil {
				// GITHUB CONTRADICTED IT, so the decision is made again from the start: the removal would be
				// accepted now, and one more answer does not end the machine. Two do.
				jit.ensureErr = nil

				for i, ends := range []bool{false, true} {
					clock = clock.Add(time.Minute)

					if err := r.Tend(t.Context()); err != nil {
						t.Fatalf("tend %d after the refusal: %v", i+1, err)
					}

					if _, err := a.Lease(t.Context(), lease.ID); errors.Is(err, alloc.ErrLeaseNotFound) != ends {
						t.Fatalf("answer %d after the refusal released the lease: want %t (%v)", i+1, ends, err)
					}
				}

				return
			}

			// ONCE THE RUNNER IS WITHDRAWN THE DECISION STANDS: the teardown goes on with no third answer,
			// is recorded as one, and ends once the backend proves it.
			if err := r.Tend(t.Context()); err != nil {
				t.Fatalf("a tend while the teardown waits: %v", err)
			}

			if held, err := a.Lease(t.Context(), lease.ID); err != nil || held.Phase != alloc.PhaseTeardown {
				t.Errorf("a teardown under way is recorded %+v (%v), want teardown", held, err)
			}

			if len(p.destroyAttempts) != 2 {
				t.Errorf("the backend was asked to stop it %d times, want again on the second tend", len(p.destroyAttempts))
			}

			p.settle(provider.InstanceName(lease.ID))

			if err := r.Tend(t.Context()); err != nil {
				t.Fatalf("the tend after the proof: %v", err)
			}

			if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
				t.Errorf("the lease after the proof = %v, want it released", err)
			}

			if len(jit.endAsks) != 2 {
				t.Errorf("asked %d times whether its runner is over, want the two that decided", len(jit.endAsks))
			}
		})
	}
}

// AN INSTANCE ITS BACKEND NAMES BY NO ID IS NEVER ENDED ON THESE ANSWERS: two of them could not be
// told to be about one machine.
func TestAnInstanceWithNoIDIsNeverEndedAsOver(t *testing.T) {
	t.Parallel()

	jit := &fakeJIT{ends: []endAnswer{{end: RunnerEndCompleted}, {end: RunnerEndCompleted}}}
	clock := time.Now()
	r := &Runner{jit: jit, log: slog.New(slog.DiscardHandler), now: func() time.Time { return clock },
		overAsksBy: time.Now().Add(30 * time.Second)}
	c := &custody{leaseID: "l1"}

	for range 2 {
		if got := r.runnerOver(t.Context(), c, &provider.Instance{Running: true}); got != RunnerEndUnknown {
			t.Errorf("runnerOver = %q, want cannot tell", got)
		}

		clock = clock.Add(time.Minute)
	}

	if len(jit.endAsks) != 0 {
		t.Errorf("asked about %v", jit.endAsks)
	}
}

// ONE PASS ASKS FOR A BOUNDED TIME, however many machines it holds, since every other teardown waits
// behind it. A machine it had no time for is asked about on the next, with nothing counted for or
// against it.
func TestAPassWithNoTimeLeftAsksNothingAndCountsNothing(t *testing.T) {
	t.Parallel()

	jit := &fakeJIT{ends: []endAnswer{{end: RunnerEndCompleted}, {end: RunnerEndCompleted}}}
	clock := time.Now()
	r := &Runner{jit: jit, log: slog.New(slog.DiscardHandler), now: func() time.Time { return clock }}
	c := &custody{leaseID: "l1"}
	inst := &provider.Instance{ID: "i-1", Running: true}

	for i, step := range []struct {
		left  time.Duration
		asked int
		want  RunnerEnd
	}{{time.Minute, 1, RunnerEndUnknown}, {-time.Second, 1, RunnerEndUnknown}, {time.Minute, 2, RunnerEndCompleted}} {
		r.overAsksBy = time.Now().Add(step.left)

		if got := r.runnerOver(t.Context(), c, inst); got != step.want || len(jit.endAsks) != step.asked {
			t.Errorf("pass %d = %q after %d questions, want %q after %d", i+1, got, len(jit.endAsks), step.want,
				step.asked)
		}

		clock = clock.Add(time.Minute)
	}
}

// THE TWO ANSWERS CONDEMN ONE MACHINE. When its destroy fails, or is not confirmed, and another of its
// name is found in its place, that one is kept with its lease until two answers of its own, and its
// runner is withdrawn again. A completion's destroy is the lease's whole, whatever instance it finds.
func TestAReplacementIsNotEndedOnTheAnswersAboutTheOneBefore(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		destroyErr error
		async      bool
		// terminal is that the backend reports the replacement as a finished record.
		terminal bool
		// completed is that the job's completion arrives before the replacement is looked at.
		completed bool
		// ended is that the lease has ended by then, and its machine is an orphan.
		ended bool
	}{
		"the destroy failed":                     {destroyErr: errors.New("the daemon did not answer")},
		"the destroy was not confirmed":          {async: true},
		"the replacement is a record":            {async: true, terminal: true},
		"its completion arrived in the meantime": {async: true, completed: true},
		"its lease ended in the meantime":        {async: true, ended: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// ON A CLOUD, whose machine is looked for by its name; on a host it is by the id it was taken over with (#2655).
			p := &fakeProvider{kind: config.ProviderEC2, asyncTeardown: tc.async, destroyErr: tc.destroyErr}
			a, host := newAllocatorWithEC2Host(t)
			lease := assignedLease(t, a)

			if err := New(a, host, &fakeJIT{setID: 7}, p, nil).Launch(t.Context(), lease, dockerSpec(),
				Job{RequestID: 11, Event: "push"}); err != nil {
				t.Fatalf("Launch: %v", err)
			}

			over := endAnswer{end: RunnerEndCompleted}
			jit := &durableFakeJIT{fakeJIT: &fakeJIT{setID: 7, ends: []endAnswer{over, over, over, over}}}
			r := New(a, host, jit, p, nil)
			clock := time.Now()
			r.now = func() time.Time { return clock }

			if err := r.Recover(t.Context()); err != nil {
				t.Fatalf("Recover: %v", err)
			}

			if err := r.Tend(t.Context()); err != nil {
				t.Fatalf("the first tend: %v", err)
			}

			clock = clock.Add(time.Minute)

			if err := r.Tend(t.Context()); !errors.Is(err, tc.destroyErr) {
				t.Fatalf("the second tend = %v, want %v", err, tc.destroyErr)
			}

			if len(p.destroyAttempts) != 1 || len(jit.ensureCalls) != 1 {
				t.Fatalf("after two answers: destroys %v, withdrawals %v; want one of each, or this proves nothing",
					p.destroyAttempts, jit.ensureCalls)
			}

			instance := provider.InstanceName(lease.ID)
			next := *p.live[instance]
			next.ID += "-again"
			next.Terminal = tc.terminal
			next.Running = !tc.terminal
			p.live[instance] = &next
			p.asyncTeardown, p.destroyErr = false, nil

			if tc.completed || tc.ended {
				r.mu.Lock()
				entry := r.custody[lease.ID]
				r.mu.Unlock()

				if tc.completed {
					if err := r.Destroy(t.Context(), entry.requestID); err != nil {
						t.Fatalf("Destroy: %v", err)
					}
				} else {
					if err := a.Release(t.Context(), lease.ID, entry.epoch.Load(), alloc.PhaseDone); err != nil {
						t.Fatalf("Release: %v", err)
					}

					if err := r.Tend(t.Context()); err != nil {
						t.Fatalf("the tend after the lease ended: %v", err)
					}
				}

				if len(p.live) != 0 {
					t.Error("the machine the lease has now was left running")
				}

				return
			}

			held := func(when string) {
				t.Helper()

				if err := r.Tend(t.Context()); err != nil {
					t.Fatalf("a tend %s: %v", when, err)
				}

				if _, err := a.Lease(t.Context(), lease.ID); err != nil || len(p.live) != 1 || len(p.destroyAttempts) != 1 {
					t.Fatalf("%s: lease %v, machines %d, destroys %v; want the replacement kept and charged", when, err,
						len(p.live), p.destroyAttempts)
				}
			}

			held("that finds the replacement")

			if tc.terminal {
				return
			}

			// A TEARDOWN ALREADY RECORDED STAYS ONE, or every later tend would be refused by the ledger.
			held("too soon to ask")
			clock = clock.Add(time.Minute)
			held("after one answer about it")
			clock = clock.Add(time.Minute)

			if err := r.Tend(t.Context()); err != nil {
				t.Fatalf("the tend after two answers about it: %v", err)
			}

			if len(p.live) != 0 || len(p.destroyAttempts) != 2 || p.destroyAttempts[1] != next.ID {
				t.Errorf("after two answers about it: destroys %v, want the replacement last", p.destroyAttempts)
			}

			if len(jit.ensureCalls) != 2 {
				t.Errorf("its runner was withdrawn %d times, want again for the replacement", len(jit.ensureCalls))
			}

			if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
				t.Errorf("the lease afterwards = %v, want it released", err)
			}
		})
	}
}

// THE WITHDRAWAL SHARES THE PASS'S TIME TO ASK, since other teardowns wait behind it, and outlives a
// cancelled pass.
func TestTheWithdrawalOfARunnerSaidOverSharesThePassesTime(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	lease := assignedLease(t, a)

	if err := New(a, host, &fakeJIT{setID: 7}, p, nil).Launch(t.Context(), lease, dockerSpec(),
		Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	over := endAnswer{end: RunnerEndCompleted}
	jit := &durableFakeJIT{fakeJIT: &fakeJIT{setID: 7, ends: []endAnswer{over, over}}}
	r := New(a, host, jit, p, nil)
	clock := time.Now()
	r.now = func() time.Time { return clock }

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	pass, cancel := context.WithCancel(t.Context())
	defer cancel()

	jit.onEnsure = func(ctx context.Context) {
		cancel()

		if by, ok := ctx.Deadline(); !ok || !by.Equal(r.overAsksBy) {
			t.Errorf("withdrawn by %s (%t), want by the end of the pass's time to ask, %s", by, ok, r.overAsksBy)
		}

		if err := ctx.Err(); err != nil {
			t.Errorf("the withdrawal ended with its pass: %v", err)
		}
	}

	if err := r.Tend(pass); err != nil {
		t.Fatalf("the first tend: %v", err)
	}

	clock = clock.Add(time.Minute)

	if err := r.Tend(pass); err == nil {
		t.Error("a cancelled pass reported no failure")
	}

	if _, err := a.Lease(t.Context(), lease.ID); err != nil || len(p.live) != 1 {
		t.Errorf("a cancelled pass left lease %v, machines %d; want both kept", err, len(p.live))
	}

	if len(jit.ensureCalls) != 1 {
		t.Fatalf("withdrawn %d times, want once", len(jit.ensureCalls))
	}
}

// WHAT WAS KNOWN OF THE MACHINE BEFORE IS NOT KNOWN OF ITS REPLACEMENT: neither a late notice naming the
// old instance nor the proof that it stopped touches the new one. IT IS NOT KEPT FOR EVER EITHER: its own
// notice, or its job's completion, still ends it and releases its lease.
func TestAReplacementIsKnownOnlyByItself(t *testing.T) {
	t.Parallel()

	for name, end := range map[string]func(t *testing.T, r *Runner, p *fakeProvider, c *custody, before, now string){
		"a notice": func(t *testing.T, r *Runner, p *fakeProvider, _ *custody, before, now string) {
			t.Helper()

			err := r.handleInterruption(t.Context(), &provider.InterruptionNotice{InstanceID: before, Action: "terminate"})
			if !errors.Is(err, errInterruptionNotOwned) || len(p.live) != 1 {
				t.Errorf("a notice naming the machine before = %v, with %d left; want it nobody's", err, len(p.live))
			}

			if err := r.handleInterruption(t.Context(),
				&provider.InterruptionNotice{InstanceID: now, Action: "terminate"}); err != nil {
				t.Errorf("its own notice: %v", err)
			}
		},
		"a completion": func(t *testing.T, r *Runner, p *fakeProvider, c *custody, _, _ string) {
			t.Helper()

			p.destroyErr = errors.New("the daemon did not answer")

			if err := r.Destroy(t.Context(), c.requestID); !errors.Is(err, dispatch.ErrCustody) || len(p.live) != 1 {
				t.Errorf("a completion whose destroy failed = %v, with %d left; want its lease held here", err, len(p.live))
			}

			p.destroyErr = nil

			if err := r.Destroy(t.Context(), c.requestID); err != nil {
				t.Errorf("the completion again: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// ON A CLOUD, whose machine is looked for by its name; on a host it is by the id it was taken over with (#2655).
			p := &fakeProvider{kind: config.ProviderEC2, asyncTeardown: true}
			a, host := newAllocatorWithEC2Host(t)
			lease := assignedLease(t, a)

			if err := New(a, host, &fakeJIT{setID: 7}, p, nil).Launch(t.Context(), lease, dockerSpec(),
				Job{RequestID: 11, Event: "push"}); err != nil {
				t.Fatalf("Launch: %v", err)
			}

			over := endAnswer{end: RunnerEndCompleted}
			r := New(a, host, &fakeJIT{setID: 7, ends: []endAnswer{over, over}}, p, nil)
			clock := time.Now()
			r.now = func() time.Time { return clock }

			if err := r.Recover(t.Context()); err != nil {
				t.Fatalf("Recover: %v", err)
			}

			for range 2 {
				if err := r.Tend(t.Context()); err != nil {
					t.Fatalf("Tend: %v", err)
				}

				clock = clock.Add(time.Minute)
			}

			r.mu.Lock()
			entry := r.custody[lease.ID]
			r.mu.Unlock()

			if entry == nil || entry.endInstance == "" {
				t.Fatalf("the machine was not condemned, so this proves nothing: %+v", entry)
			}

			// AS A STOP THE BACKEND PROVED LEAVES IT while its release is still owed.
			entry.unconfirmed.Store(false)

			instance := provider.InstanceName(lease.ID)
			before := p.live[instance].ID
			next := *p.live[instance]
			next.ID += "-again"
			p.live[instance] = &next
			p.asyncTeardown = false

			if err := r.Tend(t.Context()); err != nil || len(p.live) != 1 {
				t.Fatalf("the tend that finds the replacement: %v, with %d left", err, len(p.live))
			}

			end(t, r, p, entry, before, next.ID)

			if _, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) || len(p.live) != 0 {
				t.Errorf("afterwards the lease = %v, with %d left; want both gone", err, len(p.live))
			}
		})
	}
}

// A RECLAIM NOTICE ENDS THE MACHINE IT NAMES AND NO OTHER (#2688): the teardown looks its compute up by
// name, so one delivered late could find another machine of that name with its own job running. Both
// for a job this process runs and for one it holds.
func TestAReclaimNoticeEndsOnlyTheMachineItNames(t *testing.T) {
	t.Parallel()

	for _, held := range []bool{false, true} {
		for _, replaced := range []bool{false, true} {
			t.Run(fmt.Sprintf("held %t, replaced %t", held, replaced), func(t *testing.T) {
				t.Parallel()

				p := &fakeProvider{kind: config.ProviderEC2}
				a, host := newAllocatorWithEC2Host(t)
				r := New(a, host, &fakeJIT{setID: 7}, p, nil)
				lease := assignedLease(t, a)

				if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
					t.Fatalf("Launch: %v", err)
				}

				if held {
					if err := r.AssumeCustody(t.Context(), lease, 11); err != nil {
						t.Fatalf("AssumeCustody: %v", err)
					}

					// THE PASS THAT LEARNS WHICH INSTANCE IT HOLDS.
					if err := r.Tend(t.Context()); err != nil {
						t.Fatalf("Tend: %v", err)
					}
				}

				name := provider.InstanceName(lease.ID)
				named := p.live[name].ID

				if replaced {
					other := *p.live[name]
					other.ID = "another-machine"
					p.live[name] = &other
				}

				if err := r.handleInterruption(t.Context(), &provider.InterruptionNotice{
					InstanceID: named, Action: "terminate",
				}); err != nil {
					t.Fatalf("handleInterruption: %v", err)
				}

				if got, want := len(p.destroyAttempts), 1; replaced && got != 0 {
					t.Errorf("destroyed %v; the notice named %s", p.destroyAttempts, named)
				} else if !replaced && (got != want || p.destroyAttempts[0] != named) {
					t.Errorf("destroyed %v, want %s alone", p.destroyAttempts, named)
				}

				if !replaced {
					return
				}

				// KEPT, AND STILL CHARGED, at the passes after it too.
				if err := r.Tend(t.Context()); err != nil {
					t.Fatalf("Tend: %v", err)
				}

				if len(p.destroyAttempts) != 0 {
					t.Errorf("a later pass destroyed %v", p.destroyAttempts)
				}

				if _, err := a.Lease(t.Context(), lease.ID); err != nil {
					t.Errorf("the lease of the machine kept is gone: %v", err)
				}
			})
		}
	}
}
