package node

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
)

// pastContext is one whose time is up and that has not been told yet (#2342).
type pastContext struct{ context.Context }

func (pastContext) Deadline() (time.Time, bool) { return time.Now().Add(-time.Second), true }

// A CALLER'S OWN TIME LIMIT IS NOT THE HOST'S FAILURE.
func TestACallersTimeIsNotAHostsFailure(t *testing.T) {
	t.Parallel()

	_, _, r, _ := lost(t)

	for range 3 {
		if err := r.Sweep(pastContext{t.Context()}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a sweep out of time answered %v, want its caller's own end", err)
		}
	}

	for _, said := range r.Awaited() {
		if strings.HasPrefix(said, "this host's list has failed") {
			t.Errorf("it names %q", said)
		}
	}
}

// A CALLER'S TIME THAT RUNS OUT WHILE THE HOST LISTS is its own end too, and one whose time was up asked for no list.
func TestACallersEndIsSaidAsItsOwn(t *testing.T) {
	t.Parallel()

	p, _, r, _ := lost(t)

	var asked atomic.Int32

	p.listing(func() error { asked.Add(1); return nil })

	if _, err := r.listInTime(pastContext{t.Context()}, 0, nil); !errors.Is(err, context.DeadlineExceeded) || asked.Load() != 0 {
		t.Errorf("a list for a caller out of time = %v with %d asked, want its end and none", err, asked.Load())
	}

	synctest.Test(t, func(t *testing.T) {
		never := make(chan struct{})
		p.listing(func() error { <-never; return nil })

		ctx, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()

		if _, err := r.listInTime(ctx, 0, nil); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errListNoAnswer) {
			t.Errorf("a list whose caller's time ran out = %v, want the caller's end", err)
		}

		close(never)
		synctest.Wait()
	})
}

// A JOB HELD HERE THAT ITS HOST SAYS NOTHING OF is counted among the missing.
func TestAFailingListCountsAHeldJobItsHostSaysNothingOf(t *testing.T) {
	t.Parallel()

	a, host := newAllocatorWithHost(t)
	p := &jaillessHost{fakeProvider: &fakeProvider{kind: config.ProviderDocker}}
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	p.live = nil
	p.say(provider.InstanceName(lease.ID), errListBroke)

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	p.listing(func() error { return errListBroke })

	for range 2 {
		if err := r.Sweep(t.Context()); !errors.Is(err, errListBroke) {
			t.Fatalf("Sweep = %v", err)
		}
	}

	if got := strings.Join(r.Awaited(), "\n"); !strings.Contains(got, "with 1 job(s) missing") {
		t.Errorf("it names %q, want the job counted", got)
	}
}

// WHO HOLDS A JOB IS SAID ONCE ITS HOST HAS FOUND IT TOO.
func TestADrainNamesAnotherHolderOfAJobItsHostFinds(t *testing.T) {
	t.Parallel()

	p, _, r, lease := lost(t)
	r.toldElsewhere(lease.ID)
	p.say(provider.InstanceName(lease.ID), nil)
	p.finds = map[string]bool{provider.InstanceName(lease.ID): true}

	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}

	if want := []string{lease.ID + " held by another process of this node"}; !slices.Equal(r.Awaited(), want) {
		t.Errorf("waiting for %q, want %q", r.Awaited(), want)
	}
}

// THE LIMIT IS NAMED, and what to look at.
func TestAListOutOfTimeSaysSo(t *testing.T) {
	t.Parallel()

	for _, want := range []string{listTimeout.String(), "docker ps", "billet check"} {
		if err := noAnswerWithin(listTimeout); !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not say %q", err, want)
		}
	}
}

// renewedWorld counts the renewals of a job's lease.
type renewedWorld struct {
	*orderWorld

	renewed atomic.Int64
	never   chan struct{}
}

func (w *renewedWorld) LeaseTTL() time.Duration { return 30 * time.Second }

func (w *renewedWorld) Heartbeat(context.Context, string, int64) error {
	w.renewed.Add(1)

	return nil
}

func (w *renewedWorld) List(context.Context) ([]*provider.Instance, error) {
	<-w.never

	return nil, nil
}

// A LIST THAT NEVER ENDS HOLDS A SWEEP FOR ITS LIMIT ALONE, and no renewal at all (#2655): the leases of what this process
// holds are renewed on a clock of their own.
func TestAListThatNeverEndsHoldsNoRenewal(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		lease := &alloc.Lease{ID: strings.Repeat("a", 32), Node: "host", RequestID: 7, Epoch: 1, Phase: alloc.PhaseCustody}
		w := &renewedWorld{orderWorld: orderWorldOf(lease), never: make(chan struct{})}
		r := New(w, "host", &fakeJIT{setID: 7}, w, slog.New(slog.DiscardHandler))
		r.hold(lease, provider.InstanceName(lease.ID), lease.RequestID)

		ctx, stop := context.WithCancel(t.Context())

		var kept sync.WaitGroup
		kept.Go(func() { r.KeepAlive(ctx) })

		began := time.Now()

		if err := r.Sweep(ctx); !errors.Is(err, errListNoAnswer) {
			t.Errorf("Sweep = %v, want that the list did not answer", err)
		}

		if took := time.Since(began); took != listTimeout {
			t.Errorf("the sweep took %s, want %s", took, listTimeout)
		}

		// A LEASE RENEWED LESS THAN ONCE IN ITS TIME WOULD HAVE EXPIRED.
		if n, least := w.renewed.Load(), int64(listTimeout/w.LeaseTTL()); n <= least {
			t.Errorf("its lease was renewed %d times meanwhile, want more than %d", n, least)
		}

		stop()
		kept.Wait()
		close(w.never)
	})
}

// NO DRAIN WAITS FOR A WORKSPACE, so none is named as what one waits for.
func TestADrainNamesNoWorkspace(t *testing.T) {
	t.Parallel()

	_, _, r, lease := lost(t)
	other := strings.Repeat("f", 32)

	r.mu.Lock()
	r.unlisted.charged[other] = true
	r.learntLocked(other, recordMissing, errJailGone)
	r.mu.Unlock()

	if got := r.Awaited(); len(got) != 1 || !strings.HasPrefix(got[0], lease.ID) {
		t.Errorf("waiting for %q, want the job alone", got)
	}
}

// WHAT HOLDS NO DRAIN IS NOT NAMED: a job its host said is gone, and one it listed as ended for long enough.
func TestADrainNamesNothingItDoesNotWaitFor(t *testing.T) {
	t.Parallel()

	t.Run("said gone", func(t *testing.T) {
		t.Parallel()

		p, _, r, lease := lost(t)
		p.say(provider.InstanceName(lease.ID), nil)

		if err := r.Tend(t.Context()); err != nil {
			t.Fatalf("Tend: %v", err)
		}

		if got := r.Awaited(); r.Holding() || len(got) != 0 {
			t.Errorf("holding %v and waiting for %q, want nothing", r.Holding(), got)
		}
	})

	t.Run("listed as ended", func(t *testing.T) {
		t.Parallel()

		now := time.Now()
		a, host := newAllocatorWithHost(t)
		p := &fakeProvider{kind: config.ProviderDocker}
		r := New(a, host, &fakeJIT{setID: 7}, p, nil, clockOf(func() time.Time { return now }))
		lease := assignedLease(t, a)

		if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
			t.Fatalf("Launch: %v", err)
		}

		ended := *p.live[provider.InstanceName(lease.ID)]
		ended.Running, ended.Ended = false, true
		p.live[ended.Name] = &ended

		for range 2 {
			if err := r.Sweep(t.Context()); err != nil {
				t.Fatalf("Sweep: %v", err)
			}

			now = now.Add(time.Hour)
		}

		if got := r.Awaited(); r.Holding() || len(got) != 0 {
			t.Errorf("holding %v and waiting for %q, want nothing", r.Holding(), got)
		}
	})
}
