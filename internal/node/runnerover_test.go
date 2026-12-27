package node

import (
	"errors"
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
				clock = clock.Add(runnerAskEvery - time.Second)

				if err := r.Tend(t.Context()); err != nil {
					t.Fatalf("a tend too soon after %d: %v", tend, err)
				}

				if len(jit.endAsks) != asked || len(p.live) != 1 {
					t.Fatalf("asked again %d s after an answer", int((runnerAskEvery - time.Second).Seconds()))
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
				ends: []endAnswer{{end: RunnerEndCompleted}, {end: RunnerEndCompleted}}}}
			r := New(a, host, jit, p, nil)
			clock := time.Now()
			r.now = func() time.Time { return clock }

			if err := r.Recover(t.Context()); err != nil {
				t.Fatalf("Recover: %v", err)
			}

			if err := r.Tend(t.Context()); err != nil {
				t.Fatalf("the first tend: %v", err)
			}

			clock = clock.Add(runnerAskEvery)

			if err := r.Tend(t.Context()); (err != nil) != (tc.ensure != nil) {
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
				t.Errorf("released %t (%v)", released, err)
			}
		})
	}
}
