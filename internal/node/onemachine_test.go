package node

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// onceProvider counts the machines it started, waits at a gate where a test gives one, and either
// refuses a name in use, as Docker and Firecracker do, or starts a second machine, as CodeBuild can.
type onceProvider struct {
	*fakeProvider
	mu       sync.Mutex
	started  int
	refuses  bool
	entered  chan struct{}
	released chan struct{}
	// stopping is closed once a stop has begun, which then waits for stop.
	stopping, stop chan struct{}
}

func (p *onceProvider) Launch(ctx context.Context, spec provider.Spec) (*provider.Instance, error) {
	p.mu.Lock()
	_, taken := p.live[spec.Name]
	first := p.started == 0
	if taken && p.refuses {
		p.mu.Unlock()

		return nil, fmt.Errorf("the name %s is already in use", spec.Name)
	}

	p.started++
	inst := &provider.Instance{ID: fmt.Sprintf("%s#%d", spec.Name, p.started), Name: spec.Name, Running: true,
		RunningObserved: true}
	p.add(inst)
	p.mu.Unlock()

	if first && p.entered != nil {
		close(p.entered)

		select {
		case <-p.released:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	return inst, nil
}

func (p *onceProvider) Find(ctx context.Context, name string) (*provider.Instance, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.fakeProvider.Find(ctx, name)
}

func (p *onceProvider) List(ctx context.Context) ([]*provider.Instance, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.fakeProvider.List(ctx)
}

func (p *onceProvider) Destroy(ctx context.Context, id string) (provider.Teardown, error) {
	if p.stopping != nil {
		close(p.stopping)
		<-p.stop
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	return p.fakeProvider.Destroy(ctx, id)
}

// onceJIT mints one registration a name, as GitHub does, where refuses says so.
type onceJIT struct {
	*fakeJIT
	mu      sync.Mutex
	refuses bool
}

func (j *onceJIT) JITConfig(ctx context.Context, set int, name, dir string) (Registration, error) {
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.refuses && len(j.names) > 0 {
		return nil, fmt.Errorf("a runner named %s already exists", name)
	}

	return j.fakeJIT.JITConfig(ctx, set, name, dir)
}

func (j *onceJIT) RemoveRunner(ctx context.Context, leaseID string, id int64, name string) error {
	j.mu.Lock()
	defer j.mu.Unlock()

	return j.fakeJIT.RemoveRunner(ctx, leaseID, id, name)
}

// answered checks a repeat's answer: started, or may have started, which gives no room back.
func answered(t *testing.T, err error, started bool) {
	t.Helper()

	if started && err != nil {
		t.Errorf("the repeat was answered %v, want the first launch's own answer, started", err)
	}

	if !started && !errors.Is(err, dispatch.ErrCustody) {
		t.Errorf("the repeat was answered %v, want one that may have started", err)
	}
}

// waitingCtx says each time something is about to wait on it.
type waitingCtx struct {
	context.Context
	waits chan struct{}
}

func (c waitingCtx) Done() <-chan struct{} {
	select {
	case c.waits <- struct{}{}:
	default:
	}

	return c.Context.Done()
}

// A LEASE GETS ONE MACHINE, however often its launch reaches the node: a repeat starts none and leaves the first as
// it is, whatever the backend and GitHub would make of a second. It is answered started while that machine runs, and
// otherwise as one that may have started, never as a launch that started nothing.
func TestALaunchThatArrivesTwiceStartsOneMachine(t *testing.T) {
	t.Parallel()

	for _, backend := range []struct {
		name                   string
		nameTaken, runnerTaken bool
	}{
		{name: "a name in use is refused", nameTaken: true},
		{name: "a second machine would start"},
		{name: "GitHub refuses a second registration", runnerTaken: true},
	} {
		for _, when := range []string{"starting", "running", "being stopped", "stop failed", "stopped",
			"ended by itself", "restarted"} {
			t.Run(backend.name+"/"+when, func(t *testing.T) {
				t.Parallel()

				p := &onceProvider{fakeProvider: &fakeProvider{kind: config.ProviderDocker}, refuses: backend.nameTaken}
				jit := &onceJIT{fakeJIT: &fakeJIT{setID: 7}, refuses: backend.runnerTaken}
				a, host := newAllocatorWithHost(t)
				r := New(a, host, jit, p, nil)
				lease := assignedLease(t, a)
				job := Job{RequestID: lease.RequestID, Event: "push"}
				name := provider.InstanceName(lease.ID)
				launch := func() error { return r.Launch(t.Context(), lease, dockerSpec(), job) }

				if when == "starting" {
					p.entered, p.released = make(chan struct{}), make(chan struct{})
				}

				first := make(chan error, 1)
				go func() { first <- launch() }()

				if when == "starting" {
					<-p.entered

					// SEVERAL AT ONCE, each proved waiting for the first before it goes on.
					repeats := make(chan error, 4)
					waiting := waitingCtx{Context: t.Context(), waits: make(chan struct{}, 64)}

					for range cap(repeats) {
						go func() { repeats <- r.Launch(waiting, lease, dockerSpec(), job) }()
					}

					for range cap(repeats) {
						<-waiting.waits
					}

					if early := len(repeats); early != 0 {
						t.Errorf("%d repeats were answered before the first launch was", early)
					}

					close(p.released)

					for range cap(repeats) {
						answered(t, <-repeats, true)
					}
				}

				if err := <-first; err != nil {
					t.Fatalf("the first launch: %v", err)
				}

				gone := false

				switch when {
				case "being stopped":
					p.stopping, p.stop = make(chan struct{}), make(chan struct{})
					ended := make(chan error, 1)
					go func() { ended <- r.Destroy(t.Context(), job.RequestID) }()

					<-p.stopping
					answered(t, launch(), false)
					close(p.stop)

					if err := <-ended; err != nil {
						t.Fatalf("the destroy: %v", err)
					}
					gone = true
				case "stop failed":
					p.destroyErr = errors.New("the backend refused")
					if err := r.Destroy(t.Context(), job.RequestID); err == nil {
						t.Fatal("the destroy was answered done over a backend that refused it")
					}
				case "stopped":
					if err := r.Destroy(t.Context(), job.RequestID); err != nil {
						t.Fatalf("the destroy: %v", err)
					}
					gone = true
				case "ended by itself":
					p.live[name].Running, p.live[name].Ended = false, true
					if err := r.Sweep(t.Context()); err != nil {
						t.Fatalf("the sweep: %v", err)
					}
				case "restarted":
					r = New(a, host, jit, p, nil)
					if err := r.Recover(t.Context()); err != nil {
						t.Fatalf("the recovery: %v", err)
					}
				}

				minted := len(jit.names)
				answered(t, launch(), when == "starting" || when == "running")

				if p.started != 1 || len(jit.names) != minted || minted != 1 {
					t.Errorf("%d machines were started and %d runners registered, want 1 of each", p.started, len(jit.names))
				}

				if inst, live := p.live[name]; live == gone || live && inst.ID != name+"#1" {
					t.Errorf("the first machine is %+v, want it gone: %v", inst, gone)
				}
			})
		}
	}
}

// TWO COPIES THAT ARRIVE AT THE SAME MOMENT never both find that none has begun.
func TestLaunchesThatArriveTogetherBeginOnce(t *testing.T) {
	t.Parallel()

	r := &Runner{}

	for i := range 200 {
		var (
			firsts atomic.Int32
			wg     sync.WaitGroup
		)

		start := make(chan struct{})

		for range 8 {
			wg.Go(func() {
				<-start

				if _, first := r.beginLaunch(fmt.Sprintf("lease-%d", i)); first {
					firsts.Add(1)
				}
			})
		}

		close(start)
		wg.Wait()

		if n := firsts.Load(); n != 1 {
			t.Fatalf("%d of 8 copies of one launch found that none had begun", n)
		}
	}
}

// A FIRST LAUNCH THAT FAILED IS THE REPEAT'S ANSWER TOO, and nothing is tried again.
func TestARepeatOfAFailedLaunchGetsItsFailure(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker, launchErr: errors.New("no such image"), startsAnyway: true}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)
	job := Job{RequestID: lease.RequestID, Event: "push"}

	first := r.Launch(t.Context(), lease, dockerSpec(), job)
	if first == nil || errors.Is(first, dispatch.ErrCustody) {
		t.Fatalf("the first launch ended with %v, want a plain failure", first)
	}

	if again := r.Launch(t.Context(), lease, dockerSpec(), job); again == nil || again.Error() != first.Error() {
		t.Errorf("the repeat was answered %v, want %v", again, first)
	}

	if len(p.launched) != 1 {
		t.Errorf("%d machines were asked for, want 1", len(p.launched))
	}
}

// THE WAIT FOR A FIRST LAUNCH IS BOUNDED, by the repeat's own context and by a command's time, and ends as one that
// may have started.
func TestARepeatWaitsNoLongerThanACommand(t *testing.T) {
	t.Parallel()

	for _, by := range []string{"its bound", "its context"} {
		t.Run(by, func(t *testing.T) {
			t.Parallel()

			p := &onceProvider{fakeProvider: &fakeProvider{kind: config.ProviderDocker},
				entered: make(chan struct{}), released: make(chan struct{})}
			a, host := newAllocatorWithHost(t)
			r := New(a, host, &onceJIT{fakeJIT: &fakeJIT{setID: 7}}, p, nil)
			lease := assignedLease(t, a)
			job := Job{RequestID: lease.RequestID, Event: "push"}

			first := make(chan error, 1)
			go func() { first <- r.Launch(t.Context(), lease, dockerSpec(), job) }()

			<-p.entered

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			if by == "its bound" {
				r.repeatBound = 20 * time.Millisecond
			} else {
				time.AfterFunc(20*time.Millisecond, cancel)
			}

			err := r.Launch(ctx, lease, dockerSpec(), job)
			answered(t, err, false)

			if canceled := errors.Is(err, context.Canceled); canceled != (by == "its context") ||
				!canceled && !strings.Contains(err.Error(), "still starting after 20ms") {
				t.Errorf("the wait ended with %v, want it ended by %s", err, by)
			}

			close(p.released)

			if err := <-first; err != nil {
				t.Errorf("the first launch: %v", err)
			}
		})
	}
}

// unreadableLeases is a ledger that answers no read of a lease while unread is set, nor the next fails of them.
type unreadableLeases struct {
	LeaseStore
	unread bool
	fails  int
	reads  int
}

func (s *unreadableLeases) Lease(ctx context.Context, id string) (*alloc.Lease, error) {
	s.reads++

	if s.unread || s.reads <= s.fails {
		return nil, errors.New("the ledger did not answer")
	}

	return s.LeaseStore.Lease(ctx, id)
}

// MAY HAVE STARTED COMES TO AN END WITH NO PERSON: where there is no machine, the lease expires with nobody renewing
// it, and this node's own inventory gives its room back once the grace has passed.
func TestALaunchThatMayHaveStartedGivesItsRoomBack(t *testing.T) {
	t.Parallel()

	for _, tc := range []string{"it died before it made a machine", "its machine was stopped", "the ledger cannot be read"} {
		t.Run(tc, func(t *testing.T) {
			t.Parallel()

			var (
				mu  sync.Mutex
				now = time.Now()
			)
			clock := func() time.Time {
				mu.Lock()
				defer mu.Unlock()

				return now
			}
			pass := func(d time.Duration) {
				mu.Lock()
				defer mu.Unlock()

				now = now.Add(d)
			}

			a, err := alloc.New(openState(t), alloc.Limits{MaxVCPU: 32, MaxMemory: 128 * config.GiB},
				[]config.Tier{dockerTier()}, alloc.WithClock(clock))
			if err != nil {
				t.Fatal(err)
			}

			const host = "test-host"
			if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{Name: host, Provider: config.ProviderDocker,
				VCPU: testNodeVCPU, Memory: testNodeMemory}); err != nil {
				t.Fatal(err)
			}

			store := &unreadableLeases{LeaseStore: a}
			p := &fakeProvider{kind: config.ProviderDocker}
			r := New(store, host, &fakeJIT{setID: 7}, p, nil)
			lease := assignedLease(t, a)
			job := Job{RequestID: lease.RequestID, Event: "push"}
			want := 0

			switch tc {
			case "it died before it made a machine":
				if err := a.Bind(t.Context(), lease.ID, lease.Epoch, host); err != nil {
					t.Fatal(err)
				}
				if err := a.Advance(t.Context(), lease.ID, lease.Epoch, alloc.PhaseLaunching); err != nil {
					t.Fatal(err)
				}
			case "its machine was stopped":
				want = 1
				if err := r.Launch(t.Context(), lease, dockerSpec(), job); err != nil {
					t.Fatal(err)
				}
				if err := r.Destroy(t.Context(), job.RequestID); err != nil {
					t.Fatal(err)
				}
			case "the ledger cannot be read":
				store.unread = true
			}

			answered(t, r.Launch(t.Context(), lease, dockerSpec(), job), false)

			if len(p.launched) != want || len(p.live) != 0 {
				t.Fatalf("%d launches and %d machines, want %d and none", len(p.launched), len(p.live), want)
			}

			store.unread = false

			if _, err := a.Lease(t.Context(), lease.ID); err != nil {
				t.Fatalf("the lease is over before anything ended it: %v", err)
			}

			for range 4 {
				pass(a.LeaseTTL() + 6*time.Minute)

				if _, err := a.Reap(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := r.Sweep(t.Context()); err != nil {
					t.Fatal(err)
				}
			}

			if held, err := a.Lease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
				t.Errorf("its room was never given back: %+v, %v", held, err)
			}

			if _, kept := r.begun[lease.ID]; kept {
				t.Error("the launch is still remembered after its lease is over")
			}
		})
	}
}

// A SHORT FAILURE OF THE LEDGER COSTS A LAUNCH NOTHING BUT A MOMENT: it is asked twice more before the launch is
// answered as one that may have started, and no further once whoever asked has gone.
func TestAShortFailureToReadTheLeaseStillLaunches(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name                   string
		fails, reads, launches int
		canceled               bool
	}{
		{name: "read at the third try", fails: 2, reads: 3, launches: 1},
		{name: "never read", fails: 100, reads: 3},
		{name: "whoever asked has gone", fails: 100, reads: 1, canceled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a, host := newAllocatorWithHost(t)
			store := &unreadableLeases{LeaseStore: a, fails: tc.fails}
			p := &fakeProvider{kind: config.ProviderDocker}
			r := New(store, host, &fakeJIT{setID: 7}, p, nil)
			lease := assignedLease(t, a)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			if tc.canceled {
				cancel()
			}

			err := r.Launch(ctx, lease, dockerSpec(), Job{RequestID: lease.RequestID, Event: "push"})
			answered(t, err, tc.launches == 1)

			if store.reads != tc.reads || len(p.launched) != tc.launches {
				t.Errorf("%d reads and %d launches, want %d and %d", store.reads, len(p.launched), tc.reads, tc.launches)
			}
		})
	}
}

// WHAT IS REMEMBERED LASTS AS LONG AS THE LEASE: a sweep keeps it while the ledger has the lease open or cannot say.
func TestALaunchIsRememberedUntilItsLeaseIsOver(t *testing.T) {
	t.Parallel()

	a, host := newAllocatorWithHost(t)
	store := &unreadableLeases{LeaseStore: a}
	r := New(store, host, &fakeJIT{setID: 7}, &fakeProvider{kind: config.ProviderDocker}, nil)
	lease := assignedLease(t, a)
	job := Job{RequestID: lease.RequestID, Event: "push"}

	if err := r.Launch(t.Context(), lease, dockerSpec(), job); err != nil {
		t.Fatal(err)
	}

	if err := r.Destroy(t.Context(), job.RequestID); err != nil {
		t.Fatal(err)
	}

	swept := func(when string, want bool) {
		t.Helper()
		r.forgetBegun(t.Context())

		if _, kept := r.begun[lease.ID]; kept != want {
			t.Errorf("%s, the launch is remembered: %v, want %v", when, kept, want)
		}
	}

	swept("with its lease open", true)

	if err := a.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseDone); err != nil {
		t.Fatal(err)
	}

	store.unread = true
	swept("with a ledger that does not answer", true)

	store.unread = false
	swept("with its lease over", false)

	if err := r.Launch(t.Context(), lease, dockerSpec(), job); err == nil || errors.Is(err, dispatch.ErrCustody) {
		t.Errorf("a launch of a lease that is over was answered %v, want refused", err)
	}
}

// A FORK THAT FALLS BACK TO A COLD START IS ONE LAUNCH: it goes on starting cold, and a repeat gets the same report
// and starts neither again.
func TestAForksColdStartIsOneLaunch(t *testing.T) {
	t.Parallel()

	p := &restoringProvider{fakeProvider: &fakeProvider{kind: config.ProviderDocker},
		restoreErr: errors.Join(errors.New("the hold timed out"), provider.ErrNeverReleased)}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)
	job := Job{RequestID: lease.RequestID, Event: "push"}
	want := nodeapi.StartReport{Golden: "golden-1", Cold: nodeapi.StartColdNeverReleased}

	for _, which := range []string{"first", "repeat"} {
		report, err := r.LaunchFrom(t.Context(), lease, dockerSpec(), job, testRunnerGolden())
		if err != nil || *report != want {
			t.Errorf("the %s launch: %+v, %v, want %+v", which, report, err, want)
		}
	}

	if len(p.restored) != 1 || len(p.launched) != 1 || len(p.live) != 1 {
		t.Errorf("restored %d, launched %d, running %d, want one of each", len(p.restored), len(p.launched), len(p.live))
	}
}

// A DRAINING NODE'S REFUSAL HOLDS FOR EVERY COPY: one still on its way in starts nothing after it, for the refusal
// gave the room back; and a launch that had begun is answered for what it did, never refused.
func TestARefusedLaunchNeverBegins(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	refused := assignedLease(t, a)
	if _, begun, err := r.RefuseLaunch(t.Context(), refused.ID); begun || err != nil {
		t.Fatalf("a launch never begun was said to have: %v, %v", begun, err)
	}

	err := r.Launch(t.Context(), refused, dockerSpec(), Job{RequestID: refused.RequestID, Event: "push"})
	if err == nil || errors.Is(err, dispatch.ErrCustody) || len(p.launched) != 0 {
		t.Fatalf("a copy after the refusal was answered %v and started %d, want refused and none", err, len(p.launched))
	}

	if err := a.Release(t.Context(), refused.ID, refused.Epoch, alloc.PhaseFailed); err != nil {
		t.Fatal(err)
	}

	lease := assignedLease(t, a)
	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: lease.RequestID, Event: "push"}); err != nil {
		t.Fatalf("the launch: %v", err)
	}

	if _, begun, err := r.RefuseLaunch(t.Context(), lease.ID); !begun || err != nil {
		t.Errorf("a launch whose machine runs was answered %v, %v", begun, err)
	}

	next := New(a, host, &fakeJIT{setID: 7}, p, nil)
	if _, begun, err := next.RefuseLaunch(t.Context(), lease.ID); !begun || !errors.Is(err, dispatch.ErrCustody) {
		t.Errorf("after a restart it was answered %v, %v, want may have started", begun, err)
	}

	if len(p.launched) != 1 {
		t.Errorf("%d machines were started, want 1", len(p.launched))
	}
}

// ONE SWEEP ASKS ABOUT A BOUNDED NUMBER of ended launches, and later ones get to the rest.
func TestForgettingLaunchesIsBounded(t *testing.T) {
	t.Parallel()

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, &fakeProvider{kind: config.ProviderDocker}, nil)

	for i := range forgetAtMost + 3 {
		begun, _ := r.beginLaunch(fmt.Sprintf("over-%d", i))
		close(begun.done)
	}

	for _, want := range []int{3, 0} {
		r.forgetBegun(t.Context())

		if left := len(r.begun); left != want {
			t.Errorf("%d launches are still remembered, want %d", left, want)
		}
	}
}

// A FIRST LAUNCH THAT ENDED WITHOUT AN ANSWER may have started, never failed.
func TestARepeatOfALaunchThatGaveNoAnswerMayHaveStarted(t *testing.T) {
	t.Parallel()

	r := &Runner{}

	begun, _ := r.beginLaunch("lease-1")
	close(begun.done)

	_, repeated, err := r.RefuseLaunch(t.Context(), "lease-1")
	if !repeated {
		t.Error("a launch that had begun was said to be none")
	}

	answered(t, err, false)
}
