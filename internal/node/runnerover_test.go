package node

import (
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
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
	}{
		"twice":                               {answers: []endAnswer{over, over}, gone: 2},
		"twice, removed":                      {answers: []endAnswer{removed, removed}, gone: 2},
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
			lease := assignedLease(t, a)

			if err := New(a, host, &fakeJIT{setID: 7}, p, nil).Launch(t.Context(), lease, dockerSpec(),
				Job{RequestID: 11, Event: "push"}); err != nil {
				t.Fatalf("Launch: %v", err)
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
