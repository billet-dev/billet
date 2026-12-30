package node

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
)

// listWorld is a host whose list takes as long as it is told to.
type listWorld struct {
	*orderWorld

	// takes is atomic: a list out of time goes on reading it beside the test.
	takes atomic.Int64
	never chan struct{}
}

func (w *listWorld) List(ctx context.Context) ([]*provider.Instance, error) {
	select {
	case <-time.After(time.Duration(w.takes.Load())):
		return w.orderWorld.List(ctx)
	case <-w.never:
		return nil, nil
	}
}

func listWorldOf(t *testing.T, takes time.Duration) (*Runner, *listWorld, *syncedBuffer) {
	t.Helper()

	lease := &alloc.Lease{ID: strings.Repeat("a", 32), Node: "host", RequestID: 7, Epoch: 1, Phase: alloc.PhaseCustody}
	w := &listWorld{orderWorld: orderWorldOf(lease), never: make(chan struct{})}
	w.takes.Store(int64(takes))

	// THE LIST'S OWN TIMER WRITES IT, beside the sweep.
	said := &syncedBuffer{}

	return New(w, "host", &fakeJIT{setID: 7}, w, slog.New(slog.NewTextHandler(said, nil))), w, said
}

// A SWEEP GIVEN LONGER WAITS LONGER, says once that its list is slow, and calls listed before it acts (#2762).
func TestASweepGivenLongerWaitsForASlowList(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r, w, said := listWorldOf(t, 9*time.Minute)
		began := time.Now()

		var after time.Duration

		if err := r.SweepWithin(t.Context(), 10*time.Minute, nil, func() error {
			after = time.Since(began)

			return nil
		}); err != nil {
			t.Fatalf("SweepWithin = %v, want a list of nine minutes waited for", err)
		}

		if after != 9*time.Minute {
			t.Errorf("listed was called after %s, want it as the list came in", after)
		}

		if n := strings.Count(said.String(), "still listing"); n != 1 {
			t.Errorf("a slow list was said %d times, want once:\n%s", n, said.String())
		}

		// EVERY OTHER READING keeps its two minutes, and is not called slow as it fails.
		began = time.Now()
		if err := r.Sweep(t.Context()); !errors.Is(err, errListNoAnswer) || time.Since(began) != listTimeout {
			t.Errorf("Sweep = %v after %s, want it failed after %s", err, time.Since(began), listTimeout)
		}

		w.takes.Store(int64(time.Second))
		if err := r.Sweep(t.Context()); err != nil {
			t.Errorf("Sweep = %v once the host answers", err)
		}

		if n := strings.Count(said.String(), "still listing"); n > 2 {
			t.Errorf("a list out of time was said %d times:\n%s", n-1, said.String())
		}

		close(w.never)
	})
}

// A LIST GIVEN UP CHANGES NOTHING, is one that failed to a drain, and one given up before it began is never asked for.
func TestAListGivenUpChangesNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r, w, _ := listWorldOf(t, time.Hour)
		giveUp := make(chan struct{})

		time.AfterFunc(3*time.Minute, func() { close(giveUp) })

		listed := func() error {
			t.Error("a sweep went on past a list that was given up")

			return nil
		}
		began := time.Now()

		if err := r.SweepWithin(t.Context(), 10*time.Minute, giveUp, listed); !errors.Is(err, errListGivenUp) ||
			time.Since(began) != 3*time.Minute {
			t.Errorf("SweepWithin = %v after %s, want it given up at once", err, time.Since(began))
		}

		r.mu.Lock()
		out, failed := r.unlisted.listing, r.unlisted.listsFailed
		r.mu.Unlock()

		if out != 1 || failed != 1 {
			t.Errorf("%d lists are out and %d failed, want one of each", out, failed)
		}

		if err := r.SweepWithin(t.Context(), 10*time.Minute, giveUp, listed); !errors.Is(err, errListGivenUp) {
			t.Errorf("SweepWithin = %v, want it given up", err)
		}

		r.mu.Lock()
		if r.unlisted.listing != 1 {
			t.Errorf("%d lists are out, want none asked for once given up", r.unlisted.listing)
		}
		r.mu.Unlock()

		close(w.never)
	})
}

// A SWEEP THAT MAY NOT GO ON ONCE ITS LIST IS IN reports nothing and changes nothing.
func TestASweepStoppedAfterItsListChangesNothing(t *testing.T) {
	t.Parallel()

	_, listed, _ := listWorldOf(t, 0)
	w := &countedWorld{listWorld: listed}
	r := New(w, "host", &fakeJIT{setID: 7}, w, nil)
	stop := errors.New("stopping")

	if err := r.SweepWithin(t.Context(), 0, nil, func() error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("SweepWithin = %v, want what stopped it", err)
	}

	if w.reports != 0 || w.destroys != 0 {
		t.Errorf("a stopped sweep reported %d times and ended %d, want nothing done", w.reports, w.destroys)
	}

	if err := r.SweepWithin(t.Context(), 0, nil, func() error { return nil }); err != nil || w.reports == 0 {
		t.Errorf("SweepWithin = %v and reported %d times, want one that goes on to report", err, w.reports)
	}
}

// countedWorld counts what a sweep reports and ends.
type countedWorld struct {
	*listWorld

	reports, destroys int
}

func (w *countedWorld) Reconcile(ctx context.Context, node string, running []string, at time.Time) (int, error) {
	w.reports++

	return w.listWorld.Reconcile(ctx, node, running, at)
}

func (w *countedWorld) Destroy(ctx context.Context, id string) (provider.Teardown, error) {
	w.destroys++

	return w.listWorld.Destroy(ctx, id)
}

// cloudWorld is a cloud whose list answers nothing until its context ends.
type cloudWorld struct{ *listWorld }

func (cloudWorld) Kind() config.ProviderKind { return config.ProviderEC2 }

func (cloudWorld) List(ctx context.Context) ([]*provider.Instance, error) {
	<-ctx.Done()

	return nil, ctx.Err()
}

// A CLOUD'S LIST IS GIVEN UP TOO, and ends at the limit of the node's own sweep.
func TestACloudsListIsGivenUp(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		_, w, _ := listWorldOf(t, 0)
		r := New(w, "host", &fakeJIT{setID: 7}, cloudWorld{w}, nil)
		giveUp := make(chan struct{})
		began := time.Now()

		time.AfterFunc(5*time.Minute, func() { close(giveUp) })

		if err := r.SweepWithin(t.Context(), 10*time.Minute, giveUp, func() error {
			t.Error("a sweep went on past a list that was given up")

			return nil
		}); !errors.Is(err, errListGivenUp) || time.Since(began) != 5*time.Minute {
			t.Errorf("SweepWithin = %v after %s, want it given up", err, time.Since(began))
		}

		// AND NOTHING THAT WAITS, it ends by itself at the sweep's own limit.
		began = time.Now()

		if err := r.SweepWithin(t.Context(), 10*time.Minute, nil, func() error { return nil }); !errors.Is(err, errListNoAnswer) ||
			time.Since(began) != 10*time.Minute {
			t.Errorf("SweepWithin = %v after %s, want no answer in ten minutes", err, time.Since(began))
		}
	})
}

// earlyList is a backend whose list is of before what ran beside it.
type earlyList struct {
	*jaillessHost

	beside func()
}

func (h *earlyList) List(ctx context.Context) ([]*provider.Instance, error) {
	instances, err := h.jaillessHost.List(ctx)

	if beside := h.beside; beside != nil {
		h.beside = nil
		beside()
	}

	return instances, err
}

// A SWEEP DOES NOTHING TO A JOB THAT STARTED WHILE IT LISTED (#2762), whose machine its list cannot show: the backend is
// asked for it by name after that, so it is reported, keeps its rules and is neither ended nor lost sight of. Whether the
// ledger's word of what is charged came or not.
func TestASweepLeavesAJobStartedWhileItListedAlone(t *testing.T) {
	t.Parallel()

	for name, unread := range map[string]error{"": nil, "charges unread": errors.New("no answer")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a, host := newAllocatorWithHost(t)
			ledger := &reportingLedger{Allocator: a}
			p := &earlyList{jaillessHost: &jaillessHost{fakeProvider: &fakeProvider{kind: config.ProviderDocker}}}
			lease := assignedLease(t, a)
			machine := provider.InstanceName(lease.ID)
			eg := &fakeEgressHost{booked: []string{machine}}
			r := New(ledger, host, &fakeJIT{setID: 7}, p, nil, WithEgress(eg, false))

			p.beside = func() {
				if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: lease.RequestID, Event: "push"}); err != nil {
					t.Errorf("Launch beside a list: %v", err)
				}

				ledger.unread = unread
			}

			err := r.SweepWithin(t.Context(), 0, nil, func() error { return nil })
			if unread == nil && err != nil {
				t.Fatalf("SweepWithin: %v", err)
			}

			if len(p.destroyAttempts) != 0 {
				t.Errorf("the sweep ended %v, a job that had just started", p.destroyAttempts)
			}

			if len(eg.reconciled) != 1 || !eg.reconciled[0][machine] {
				t.Errorf("egress was told %v runs, want the job that had just started", eg.reconciled)
			}

			if n := p.askedOf(machine); n == 0 {
				t.Error("the backend was not asked for a job its list was too early to show")
			}

			if unread == nil && !slices.Contains(ledger.last(t), lease.ID) {
				t.Errorf("reported %v, want the job that had just started among it", ledger.last(t))
			}

			r.mu.Lock()
			runs, rec := r.runsLocked(lease.ID), r.unlisted.records[lease.ID]
			r.mu.Unlock()

			if !runs || rec != nil && rec.state == recordGone {
				t.Errorf("runs here %v and recorded %+v, want a job that runs here", runs, rec)
			}

			got, err := a.Lease(t.Context(), lease.ID)
			if err != nil || got.Phase.Terminal() {
				t.Errorf("its lease is %+v, %v, want it open", got, err)
			}
		})
	}
}

// startHoldingProvider starts nothing while it lists, as Firecracker does.
type startHoldingProvider struct{ provider.Provider }

func (startHoldingProvider) ListHoldsStarts() {}

func TestARunnerSaysWhetherItsBackendsListHoldsStarts(t *testing.T) {
	t.Parallel()

	if !(&Runner{provider: startHoldingProvider{}}).ListHoldsStarts() {
		t.Error("a backend whose list holds starts is not said to")
	}

	if (&Runner{provider: struct{ provider.Provider }{}}).ListHoldsStarts() {
		t.Error("a backend that says nothing of it is said to hold starts")
	}
}
