package node

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
)

// idHost is a host that finds a machine by its id too, as Docker does, its machines safe to look at from several
// goroutines.
type idHost struct {
	*fakeProvider

	mu sync.Mutex
	// looks is how many machines were asked for by their id.
	looks int
}

func (h *idHost) Find(ctx context.Context, name string) (*provider.Instance, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.fakeProvider.Find(ctx, name)
}

func (h *idHost) List(ctx context.Context) ([]*provider.Instance, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.fakeProvider.List(ctx)
}

func (h *idHost) FindMachine(_ context.Context, id string) (*provider.Instance, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.looks++

	if h.findErr != nil {
		return nil, false, h.findErr
	}

	for _, inst := range h.live {
		if inst.ID == id {
			return inst, true, nil
		}
	}

	return nil, false, nil
}

func newIDHost() *idHost { return &idHost{fakeProvider: &fakeProvider{kind: config.ProviderDocker}} }

// startedJob is a job this process started, on a host whose machines have an id apart from their name.
func startedJob(t *testing.T) (*idHost, *alloc.Allocator, *Runner, *alloc.Lease) {
	t.Helper()

	a, host := newAllocatorWithHost(t)
	p := newIDHost()
	r := New(a, host, &durableFakeJIT{fakeJIT: &fakeJIT{setID: 7}}, p, nil)
	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: lease.RequestID, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	return p, a, r, lease
}

// takenOver is a new process of r's node, which took over what runs there.
func takenOver(t *testing.T, a *alloc.Allocator, r *Runner, p provider.Provider) *Runner {
	t.Helper()

	next := New(a, r.node, &durableFakeJIT{fakeJIT: &fakeJIT{setID: 7}}, p, nil)
	if err := next.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	return next
}

// renamedByHand gives the machine named was a name billet did not give it.
func renamedByHand(p *idHost, was string) *provider.Instance {
	inst := *p.live[was]
	inst.Name = "by-hand"

	delete(p.live, was)
	p.live[inst.Name] = &inst

	return &inst
}

func look(t *testing.T, r *Runner) {
	t.Helper()

	if err := errors.Join(r.Sweep(t.Context()), r.Tend(t.Context()), r.Sweep(t.Context()), r.Tend(t.Context())); err != nil {
		t.Fatalf("Sweep and Tend: %v", err)
	}
}

// A JOB'S MACHINE IS THE ONE WITH ITS ID (#2655), whatever its name is now: Docker gives a running container another name
// for whoever asks, and says then that nothing has the old one.
func TestAJobRenamedByHandIsStillHere(t *testing.T) {
	t.Parallel()

	t.Run("running", func(t *testing.T) {
		t.Parallel()

		p, _, r, lease := startedJob(t)
		renamedByHand(p, provider.InstanceName(lease.ID))
		look(t, r)

		r.mu.Lock()
		rec := r.unlisted.records[lease.ID]
		r.mu.Unlock()

		if !r.Holding() || rec != nil {
			t.Fatalf("holding %v with a record %+v, want the job, which its host's list shows", r.Holding(), rec)
		}

		if err := r.Destroy(t.Context(), lease.RequestID); err != nil || len(p.live) != 0 {
			t.Errorf("Destroy = %v, and %d machine(s) are left", err, len(p.live))
		}
	})

	t.Run("ended by itself", func(t *testing.T) {
		t.Parallel()

		p, _, r, lease := startedJob(t)
		now := time.Now()
		r.now = func() time.Time { return now }

		inst := renamedByHand(p, provider.InstanceName(lease.ID))
		inst.Running, inst.Ended = false, true
		look(t, r)

		if !r.Holding() {
			t.Fatal("one sweep's word ended the job")
		}

		now = now.Add(time.Hour)
		look(t, r)

		if r.Holding() {
			t.Error("the drain waits for a job whose machine its host lists as ended")
		}
	})

	t.Run("taken over", func(t *testing.T) {
		t.Parallel()

		p, a, r, lease := startedJob(t)
		next := takenOver(t, a, r, p)

		renamedByHand(p, provider.InstanceName(lease.ID))
		look(t, next)

		// AND A RECOVERY LATER, which every registration begins.
		if err := next.Recover(t.Context()); err != nil {
			t.Fatalf("Recover: %v", err)
		}

		if got, err := a.Lease(t.Context(), lease.ID); !next.Holding() || err != nil || got.Phase.Terminal() {
			t.Fatalf("holding %v, and its lease is %+v (%v), want the job", next.Holding(), got, err)
		}

		if err := next.Destroy(t.Context(), lease.RequestID); err != nil || len(p.live) != 0 {
			t.Errorf("Destroy = %v, and %d machine(s) are left", err, len(p.live))
		}
	})
}

// ANOTHER MACHINE UNDER A JOB'S NAME IS NOT THE JOB, and is not ended for it.
func TestAnotherMachineUnderAJobsNameIsNotEndedForIt(t *testing.T) {
	t.Parallel()

	for title, tc := range map[string]struct{ renamed, taken bool }{
		"it runs under another name":                {renamed: true},
		"it is gone":                                {},
		"taken over, and runs under another name":   {renamed: true, taken: true},
		"taken over, and gone, its lease let go of": {taken: true},
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			p, a, r, lease := startedJob(t)
			name := provider.InstanceName(lease.ID)

			if tc.taken {
				r = takenOver(t, a, r, p)
			}

			if tc.renamed {
				renamedByHand(p, name)
			}

			p.live[name] = &provider.Instance{ID: "another", Name: name, Running: true, RunningObserved: true}

			if err := r.Sweep(t.Context()); err != nil {
				t.Fatalf("Sweep: %v", err)
			}

			err := r.Destroy(t.Context(), lease.RequestID)

			if slices.Contains(p.destroyAttempts, "another") {
				t.Errorf("another machine was ended for the job: %q (Destroy = %v)", p.destroyAttempts, err)
			}

			if _, left := p.live["by-hand"]; left || err != nil {
				t.Errorf("Destroy = %v, and the job's own machine is left: %v", err, left)
			}
		})
	}
}

// A FAILED LAUNCH'S MACHINE IS KNOWN BY ITS ID TOO once its cleanup found it: under another name it still runs.
func TestAFailedLaunchsMachineIsKnownByItsID(t *testing.T) {
	t.Parallel()

	a, host := newAllocatorWithHost(t)
	p := newIDHost()
	p.launchErr, p.startsAnyway, p.asyncTeardown = errors.New("the answer was lost"), true, true
	r := New(a, host, &durableFakeJIT{fakeJIT: &fakeJIT{setID: 7}}, p, nil)
	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: lease.RequestID, Event: "push"}); err == nil {
		t.Fatal("a launch that failed was answered as done")
	}

	renamedByHand(p, provider.InstanceName(lease.ID))
	look(t, r)

	if got, err := a.Lease(t.Context(), lease.ID); !r.Holding() || err != nil || got.Phase.Terminal() {
		t.Fatalf("holding %v, and its lease is %+v (%v), want it held while its machine runs", r.Holding(), got, err)
	}

	p.asyncTeardown = false
	look(t, r)

	if r.Holding() || len(p.live) != 0 {
		t.Errorf("holding %v with %d machine(s) left, want none", r.Holding(), len(p.live))
	}
}

// CUSTODY THAT KNOWS NO MACHINE LEARNS IT WHERE IT FIRST FINDS ONE, and no other after.
func TestCustodyLearnsItsMachineOnce(t *testing.T) {
	t.Parallel()

	a, host := newAllocatorWithHost(t)
	p := newIDHost()
	p.launchErr, p.asyncTeardown = errors.New("the answer was lost"), true
	r := New(a, host, &durableFakeJIT{fakeJIT: &fakeJIT{setID: 7}}, p, nil)
	lease := assignedLease(t, a)
	name := provider.InstanceName(lease.ID)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: lease.RequestID, Event: "push"}); err == nil {
		t.Fatal("a launch that failed was answered as done")
	}

	// IT LANDS AFTER ITS CLEANUP LOOKED, and is given another name once custody saw it.
	p.add(&provider.Instance{ID: "its own", Name: name, Running: true, RunningObserved: true})

	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}

	renamedByHand(p, name)
	p.add(&provider.Instance{ID: "another", Name: name, Running: true, RunningObserved: true})
	look(t, r)

	r.mu.Lock()
	machine := r.machineLocked(lease.ID)
	r.mu.Unlock()

	if machine != "its own" || slices.Contains(p.destroyAttempts, "another") {
		t.Errorf("its machine is %q, and %q were stopped, want its own alone", machine, p.destroyAttempts)
	}
}

// THE ID CUSTODY LEARNS IS READ BY A LIST BESIDE IT, which the race detector watches: a tend holds another lock.
func TestAMachinesIDIsLearntBesideAList(t *testing.T) {
	t.Parallel()

	_, _, r, lease := startedJob(t)
	c := &custody{leaseID: lease.ID, name: "billet-held"}

	r.mu.Lock()
	r.custody["held"] = c
	r.mu.Unlock()

	var both sync.WaitGroup

	inst := &provider.Instance{ID: "its own", Name: "billet-held"}
	begin := make(chan struct{})

	both.Go(func() {
		<-begin
		r.bind(c, inst)
	})
	both.Go(func() {
		<-begin
		r.mu.Lock()
		defer r.mu.Unlock()

		r.byMachineLocked([]*provider.Instance{inst})
	})

	close(begin)
	both.Wait()

	if c.instance != "its own" {
		t.Errorf("its machine is %q", c.instance)
	}
}

// WHERE A HOST FINDS MACHINES BY NAME ALONE, another under a job's name says nothing of the job.
func TestAnotherMachineOnAHostWithoutIDsSaysNothing(t *testing.T) {
	t.Parallel()

	p, _, r, lease := startedJob(t)
	r.provider = p.fakeProvider
	name := provider.InstanceName(lease.ID)
	p.live[name] = &provider.Instance{ID: "another", Name: name, Running: true}

	if _, _, err := r.findMachine(t.Context(), name); !errors.Is(err, errOtherMachine) {
		t.Errorf("findMachine = %v, want %v", err, errOtherMachine)
	}
}

// A JOB THIS PROCESS STARTED IS OVER ONCE ITS HOST SAYS THAT IT IS NOT THERE (#2655), whether or not its lease is: a
// completion may never come. One that does is answered as ever, by the host asked to end that machine.
func TestARunningJobItsHostHasNoMoreHoldsNoDrain(t *testing.T) {
	t.Parallel()

	for title, over := range map[string]bool{"its lease is open": false, "its lease is over": true} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			p, a, r, lease := startedJob(t)

			if over {
				if err := a.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseFailed); err != nil {
					t.Fatalf("Release: %v", err)
				}
			}

			// A HOST THAT DOES NOT ANSWER SAYS NOTHING of it.
			inst := p.live[provider.InstanceName(lease.ID)]
			p.live, p.findErr = nil, errors.New("the daemon did not answer")
			look(t, r)

			if !r.Holding() || len(r.Awaited()) != 1 {
				t.Fatalf("holding %v and waiting for %q before its host answered", r.Holding(), r.Awaited())
			}

			p.findErr = nil
			look(t, r)
			look(t, r)

			if r.Holding() || len(r.Awaited()) != 0 {
				t.Errorf("holding %v and waiting for %q, want nothing", r.Holding(), r.Awaited())
			}

			p.destroyErr = errors.New("the daemon did not answer")
			if err := r.Destroy(t.Context(), lease.RequestID); !errors.Is(err, p.destroyErr) {
				t.Errorf("a completion the host did not answer = %v", err)
			}

			p.destroyErr = nil
			if err := r.Destroy(t.Context(), lease.RequestID); err != nil || !slices.Equal(p.destroyed, []string{inst.ID}) {
				t.Errorf("its completion = %v, and %q were stopped, want %s", err, p.destroyed, inst.ID)
			}
		})
	}
}

// A JOB WHOSE LEASE IS OVER AND WHOSE MACHINE RUNS UNLISTED IS ENDED, not forgotten.
func TestARunningJobWhoseLeaseIsOverIsEndedWhereItsHostFindsIt(t *testing.T) {
	t.Parallel()

	p, a, r, lease := startedJob(t)
	r.provider = &unlisting{idHost: p}

	if err := a.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseFailed); err != nil {
		t.Fatalf("Release: %v", err)
	}

	look(t, r)

	if r.Holding() || len(p.live) != 0 {
		t.Errorf("holding %v with %d machine(s) left, want none", r.Holding(), len(p.live))
	}
}

// unlisting is a host whose list is empty, whatever runs there.
type unlisting struct{ *idHost }

func (h *unlisting) List(context.Context) ([]*provider.Instance, error) { return nil, nil }

// A JOB THAT IS OVER IS NOT ASKED ABOUT AGAIN while it waits for a completion, so a host that answers no more brings it
// back into no drain and no report.
func TestAJobItsHostHasNoMoreIsNotAskedAboutAgain(t *testing.T) {
	t.Parallel()

	p, a, r, lease := startedJob(t)
	if err := a.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseFailed); err != nil {
		t.Fatalf("Release: %v", err)
	}

	p.live = nil
	look(t, r)

	if p.looks == 0 || r.Holding() {
		t.Fatalf("holding %v after %d questions, want one answered", r.Holding(), p.looks)
	}

	before := p.looks
	p.findErr = errors.New("the daemon did not answer")
	look(t, r)

	if p.looks != before || r.Holding() {
		t.Errorf("holding %v and asked %d more time(s), want neither", r.Holding(), p.looks-before)
	}
}

// A JOB THAT STARTED SINCE THE CHARGES WERE READ is not in them, and that says nothing of its lease.
func TestAJobStartedSinceTheChargesIsNotAskedAbout(t *testing.T) {
	t.Parallel()

	a, host := newAllocatorWithHost(t)
	ledger := &reportingLedger{Allocator: a}
	p := newIDHost()
	r := New(ledger, host, &durableFakeJIT{fakeJIT: &fakeJIT{setID: 7}}, &unlisting{idHost: p}, nil)
	lease := assignedLease(t, a)

	var launched error

	// THE LATER OF THE TWO READS runs this too, and it starts the job once.
	reads := 0
	ledger.afterRead = func() {
		reads++
		if reads == 2 {
			launched = r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: lease.RequestID, Event: "push"})
		}
	}

	if err := r.Sweep(t.Context()); err != nil || launched != nil || reads < 2 {
		t.Fatalf("Sweep = %v and Launch = %v after %d reads", err, launched, reads)
	}

	if p.looks != 0 || len(p.live) != 1 || !r.Holding() {
		t.Errorf("asked %d time(s), with %d machine(s) and holding %v", p.looks, len(p.live), r.Holding())
	}
}

// A FAILED LAUNCH WHOSE NAME ANOTHER JOB'S MACHINE HAS, given it by hand, ends nothing of that job: the name is why it
// failed.
func TestAFailedLaunchLeavesAnotherJobsMachineAlone(t *testing.T) {
	t.Parallel()

	for title, takenOverFirst := range map[string]bool{"started here": false, "taken over": true} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			p, a, r, first := startedJob(t)
			if takenOverFirst {
				r = takenOver(t, a, r, p)
			}

			second := assignedLease(t, a)

			inst := renamedByHand(p, provider.InstanceName(first.ID))
			delete(p.live, inst.Name)
			inst.Name = provider.InstanceName(second.ID)
			p.live[inst.Name] = inst
			p.launchErr = errors.New("the name is in use")

			err := r.Launch(t.Context(), second, dockerSpec(), Job{RequestID: second.RequestID, Event: "push"})
			if !errors.Is(err, dispatch.ErrCustody) {
				t.Fatalf("Launch = %v, want its lease kept", err)
			}

			if err := errors.Join(r.Sweep(t.Context()), r.Tend(t.Context())); !errors.Is(err, errOthersMachine) {
				t.Errorf("Sweep and Tend = %v, want that they could not tell", err)
			}

			if len(p.destroyed) != 0 || len(p.live) != 1 {
				t.Errorf("%q were stopped and %d machine(s) are left, want the first job's alone", p.destroyed, len(p.live))
			}
		})
	}
}

// A MACHINE A FAILED LAUNCH LEFT IS KNOWN BY ITS ID FROM THE LIST THAT SHOWS IT, so one renamed before custody asks for it
// is not taken for one that never came.
func TestAFailedLaunchsMachineIsKnownFromAList(t *testing.T) {
	t.Parallel()

	a, host := newAllocatorWithHost(t)
	now := time.Now()
	p := newIDHost()
	r := New(a, host, &durableFakeJIT{fakeJIT: &fakeJIT{setID: 7}}, p, nil, clockOf(func() time.Time { return now }))
	lease := assignedLease(t, a)
	name := provider.InstanceName(lease.ID)

	p.launchErr = errors.New("the answer was lost")
	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: lease.RequestID, Event: "push"}); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Launch = %v, want its lease kept", err)
	}

	p.live = map[string]*provider.Instance{name: {ID: "late", Name: name, Running: true}}
	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	renamedByHand(p, name)

	for range 3 {
		now = now.Add(strayGrace + time.Second)
		if err := r.Tend(t.Context()); err != nil {
			t.Fatalf("Tend: %v", err)
		}
	}

	if !slices.Equal(p.destroyed, []string{"late"}) || r.HoldsInCustodyForTest(lease.ID) {
		t.Errorf("%q were stopped and custody is %v, want its machine ended", p.destroyed, r.HoldsInCustodyForTest(lease.ID))
	}
}

// A QUESTION BY NAME THAT IS OUT AS A JOB IS TAKEN OVER says nothing of the machine it is known by since.
func TestTakingAJobOverOvertakesAQuestionByItsName(t *testing.T) {
	t.Parallel()

	p, a, first, lease := startedJob(t)
	r := New(a, first.node, &durableFakeJIT{fakeJIT: &fakeJIT{setID: 7}}, p, nil)
	name := provider.InstanceName(lease.ID)

	q := &question{}
	r.mu.Lock()
	r.unlisted.asking = map[string]*questions{name: {now: q}}
	r.mu.Unlock()

	r.adopt(lease, p.live[name])

	r.mu.Lock()
	defer r.mu.Unlock()

	if !q.overtaken {
		t.Error("the question still counts, want it asked again by the machine's id")
	}
}

// A JOB THAT IS OVER HAS NO LAUNCH TO REPORT AS RUNNING, though its entry waits for the completion.
func TestALaunchSentAgainOfAJobItsHostHasNoMoreMayHaveStarted(t *testing.T) {
	t.Parallel()

	p, _, r, lease := startedJob(t)
	p.live = nil
	look(t, r)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: lease.RequestID, Event: "push"}); !errors.Is(err, dispatch.ErrCustody) {
		t.Errorf("the launch sent again = %v, want that it may have started", err)
	}
}

// WHAT RUNS HERE KEEPS ITS CACHE SESSION, though an inventory of before its start leaves it out.
func TestWhatThisProcessRunsIsNotOfAnOldInventory(t *testing.T) {
	t.Parallel()

	p, _, r, lease := startedJob(t)
	name := provider.InstanceName(lease.ID)

	if !r.runsMachine(name) || r.runsMachine("billet-another") || r.runsMachine("by-hand") {
		t.Error("it does not say that its job runs, or says so of another")
	}

	p.live = nil
	look(t, r)

	if r.runsMachine(name) {
		t.Error("a job that is over is said to run")
	}

	r.mu.Lock()
	delete(r.running, lease.RequestID)
	delete(r.runningLease, lease.RequestID)
	r.launching[lease.ID] = &custody{}
	r.mu.Unlock()

	if !r.runsMachine(name) {
		t.Error("a job whose launch is under way is not said to run")
	}
}

// A RECOVERY CLOSES NO CACHE SESSION OF A JOB THAT STARTED WHILE IT READ THE LEDGER, which its list and its charges leave
// out.
func TestARecoveryLeavesTheCacheOfAJobStartedMeanwhile(t *testing.T) {
	t.Parallel()

	a, host := newAllocatorWithHost(t)
	ledger := &reportingLedger{Allocator: a}
	p := newIDHost()

	service, err := NewCacheService("http://172.20.0.1:7718", "test-deployment", t.TempDir(),
		&fakeCacheStore{}, &fakeVolumeAttacher{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewCacheService: %v", err)
	}

	r := New(ledger, host, &durableFakeJIT{fakeJIT: &fakeJIT{setID: 7}}, p, nil, WithCacheService(service))
	lease := assignedLease(t, a)
	name := provider.InstanceName(lease.ID)
	before := name + "0"

	for _, session := range []string{before, name} {
		if _, err := service.Prepare(session, provider.TrustTrusted); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
	}

	reads := 0
	ledger.afterRead = func() {
		reads++
		if reads == 2 {
			r.mu.Lock()
			r.running[lease.RequestID] = &provider.Instance{ID: "started", Name: name, Running: true}
			r.runningLease[lease.RequestID] = lease
			r.mu.Unlock()
		}
	}

	// ITS LEASE IS NOT LAUNCHED YET for the ledger, whose charges leave it out.
	if err := r.Recover(t.Context()); err != nil || reads < 2 {
		t.Fatalf("Recover = %v after %d reads", err, reads)
	}

	service.mu.Lock()
	defer service.mu.Unlock()

	var left []string
	for _, session := range service.byToken {
		if !session.closing.Load() {
			left = append(left, session.instance)
		}
	}

	if !slices.Equal(left, []string{name}) {
		t.Errorf("the sessions left are %q, want the started job's alone", left)
	}
}

// A TART VM THAT ITS HOST FINDS BY NO NAME MAY HAVE BEEN RENAMED, so the job that this process started holds a drain
// until its completion.
func TestARunningJobOnTartIsNotOverForWantOfItsName(t *testing.T) {
	t.Parallel()

	p, _, r, _ := startedJob(t)
	p.kind = config.ProviderTart
	p.live = nil

	look(t, r)
	look(t, r)

	if !r.Holding() {
		t.Error("the node holds nothing, want the job counted until its completion")
	}
}
