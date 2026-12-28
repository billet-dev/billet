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
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
)

// retiredMember is a listener's one idle pool member, launched on a node, whose retirement the test
// asks for.
func retiredMember(t *testing.T, l *Listener, a *alloc.Allocator) alloc.PoolRunner {
	t.Helper()

	if err := l.reconcilePool(t.Context(), 1); err != nil {
		t.Fatal(err)
	}

	runners, err := a.PoolRunners(t.Context(), l.tier)
	if err != nil || len(runners) != 1 {
		t.Fatalf("the pool holds %v, %v, want one member", runners, err)
	}

	if err := a.RetirePoolRunner(t.Context(), runners[0].LeaseID); err != nil {
		t.Fatal(err)
	}

	runners[0].Status = alloc.PoolRunnerRetiring

	return runners[0]
}

// holderRunner starts a machine on a node, and says of every retirement what holder does.
type holderRunner struct {
	a      *alloc.Allocator
	holder error
	// mu guards what it was asked.
	mu    sync.Mutex
	asked []string
	plain int
	// target is the one its runners are recorded on.
	target string
	// fails is what a launch answers once its runner is registered.
	fails error
	// unregistered is a launch that failed before its runner was registered.
	unregistered bool
	// ends runs as a machine is ended through its holder.
	ends func()
}

func (r *holderRunner) Launch(ctx context.Context, lease *alloc.Lease, job dispatch.Job) error {
	if err := r.a.Bind(ctx, lease.ID, lease.Epoch, lease.TargetNode); err != nil {
		return err
	}

	if r.unregistered {
		return r.fails
	}

	if err := r.a.RegisterPoolRunner(ctx, alloc.PoolRunner{LeaseID: lease.ID, Tier: lease.Tier,
		LaunchRequestID: job.RequestID, RunnerName: "named-by-github-" + lease.ID, GitHubTarget: r.target}); err != nil {
		return err
	}

	return r.fails
}

func (r *holderRunner) Destroy(context.Context, int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.plain++

	return nil
}

func (r *holderRunner) DestroyCompletedBound(_ context.Context, request int64, result, leaseID, node string, epoch int64,
	outcome alloc.Phase, _ dispatch.CacheAuthority,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.asked = append(r.asked, holderAsk(request, leaseID, node, epoch, outcome, result))

	if r.ends != nil {
		r.ends()
	}

	return r.holder
}

func holderAsk(request int64, leaseID, node string, epoch int64, outcome alloc.Phase, result string) string {
	return fmt.Sprintf("%d: %s on %s at %d as %s with %q", request, leaseID, node, epoch, outcome, result)
}

func holderListener(t *testing.T, r *holderRunner, opts ...Option) *Listener {
	t.Helper()

	only := tier("billet-2vcpu-holder")
	r.a = newAllocator(t, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, []config.Tier{only})

	return NewListener(r.a, only.Label, &fakeSession{}, append([]Option{WithRunner(r)}, opts...)...)
}

// AN IDLE MEMBER WHOSE NODE CANNOT BE ASKED KEEPS ITS LEASE, asked of the node its lease names and
// never of whichever nodes are back, and is retired once that node answers.
func TestARetirementWaitsForTheNodeThatHoldsTheMachine(t *testing.T) {
	t.Parallel()

	r := &holderRunner{holder: dispatch.ErrHolderUnavailable}
	l := holderListener(t, r)
	member := retiredMember(t, l, r.a)

	lease, err := r.a.Lease(t.Context(), member.LeaseID)
	if err != nil || lease.Node == "" {
		t.Fatalf("the member's lease is %+v, %v, want one bound to a node", lease, err)
	}

	if l.running[member.LaunchRequestID] == nil {
		t.Fatal("the listener renews no lease for the member, so nothing could show that it stops")
	}

	l.retirePoolMember(t.Context(), member)

	// RENEWED NO MORE, so one whose node never returns is quarantined.
	if l.running[member.LaunchRequestID] != nil {
		t.Error("the listener goes on renewing the lease of a member it cannot reach")
	}

	want := []string{holderAsk(member.LaunchRequestID, member.LeaseID, lease.Node, lease.Epoch, alloc.PhaseDone, "")}
	if !slices.Equal(r.asked, want) || r.plain != 0 {
		t.Errorf("asked %v and %d by request alone, want %v", r.asked, r.plain, want)
	}
	if got, err := r.a.Lease(t.Context(), member.LeaseID); err != nil || got.Phase.Terminal() {
		t.Fatalf("the lease is %+v, %v, want it still charged", got, err)
	}
	if runners, err := r.a.PoolRunners(t.Context(), l.tier); err != nil || len(runners) != 1 {
		t.Fatalf("the pool holds %v, %v, want the retirement still journaled", runners, err)
	}

	// ITS NEXT PASS ASKS AGAIN, from the row alone.
	r.holder = nil
	if err := l.reconcilePool(t.Context(), 0); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(r.asked, append(want, want...)) || r.plain != 0 {
		t.Errorf("asked %v and %d by request alone, want its node asked again", r.asked, r.plain)
	}
	if runners, err := r.a.PoolRunners(t.Context(), l.tier); err != nil || len(runners) != 0 {
		t.Errorf("the pool holds %v, %v once its node answered, want none", runners, err)
	}
	if got, err := r.a.Lease(t.Context(), member.LeaseID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Errorf("the lease is %+v, %v once its node answered, want it given back", got, err)
	}
}

type targetRegistry struct {
	mu    sync.Mutex
	err   error
	asked int
}

func (r *targetRegistry) RemoveRunner(context.Context, int64, string) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.asked++

	return 0, r.err
}

// A RUNNER OF THE TARGET ITS TIER LEFT is withdrawn there, where GitHub can say it is busy, and one
// of a target no longer served is not touched.
func TestARetirementIsWithdrawnFromTheTargetOfItsRunner(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		target            string
		busy              bool
		here, there, ends int
	}{
		"its own target":       {target: "acme", here: 1, ends: 1},
		"spelled another way":  {target: "ACME", here: 1, ends: 1},
		"not recorded":         {here: 1, ends: 1},
		"another, idle there":  {target: "Other", there: 1, ends: 1},
		"another, busy there":  {target: "other", busy: true, there: 1},
		"one no longer served": {target: "gone"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			here, there := &targetRegistry{}, &targetRegistry{}
			if c.busy {
				there.err = ErrRunnerBusy
			}

			r := &holderRunner{target: c.target}
			l := holderListener(t, r, WithRunnerRegistry(here), WithGitHubTarget("acme"),
				withRegistries(func(path string) RunnerRegistry {
					if path == "Other" || path == "other" {
						return there
					}

					return nil
				}))
			member := retiredMember(t, l, r.a)

			l.retirePoolMember(t.Context(), member)

			if here.asked != c.here || there.asked != c.there || len(r.asked) != c.ends {
				t.Errorf("asked its own target %d, the other %d and its node %d, want %d, %d and %d",
					here.asked, there.asked, len(r.asked), c.here, c.there, c.ends)
			}
		})
	}
}

// THE LEASE SAYS WHERE A MEMBER IS REGISTERED when its row does not, as a recovery that found the
// runner and could not finish leaves them: its tier's own target would answer that it has none.
func TestARetirementAsksTheTargetItsLeaseRecords(t *testing.T) {
	t.Parallel()

	here, there := &targetRegistry{}, &targetRegistry{err: ErrRunnerBusy}
	r := &holderRunner{}
	l := holderListener(t, r, WithRunnerRegistry(here), WithGitHubTarget("acme"),
		withRegistries(func(path string) RunnerRegistry {
			if path == "old" {
				return there
			}

			return nil
		}))
	member := retiredMember(t, l, r.a)

	lease, err := r.a.Lease(t.Context(), member.LeaseID)
	if err != nil {
		t.Fatal(err)
	}

	if err := r.a.RecordLeaseGitHubTarget(t.Context(), lease.ID, lease.Epoch, "old"); err != nil {
		t.Fatal(err)
	}

	l.retirePoolMember(t.Context(), member)

	if here.asked != 0 || there.asked != 1 || len(r.asked) != 0 {
		t.Errorf("asked its tier's target %d, its own %d and its node %d, want 0, 1 and 0",
			here.asked, there.asked, len(r.asked))
	}

	now, err := r.a.PoolRunnerByLease(t.Context(), member.LeaseID)
	if err != nil || now.Status != alloc.PoolRunnerBusy || now.GitHubTarget != "old" {
		t.Errorf("the member is %+v, %v, want it kept busy on the target that said so", now, err)
	}
}

// AND WHERE THAT CANNOT BE WRITTEN DOWN NOBODY IS ASKED, and its retirement is tried again.
func TestARetirementWhoseTargetIsNotRecordedAsksNobody(t *testing.T) {
	t.Parallel()

	here, there := &targetRegistry{}, &targetRegistry{}
	r := &holderRunner{}
	l := holderListener(t, r, WithRunnerRegistry(here), WithGitHubTarget("acme"),
		withRegistries(func(path string) RunnerRegistry {
			if path == "old" {
				return there
			}

			return nil
		}))
	member := retiredMember(t, l, r.a)

	lease, err := r.a.Lease(t.Context(), member.LeaseID)
	if err != nil {
		t.Fatal(err)
	}

	if err := r.a.RecordLeaseGitHubTarget(t.Context(), lease.ID, lease.Epoch, "old"); err != nil {
		t.Fatal(err)
	}

	// ANOTHER NAME THAN ITS ROW HAS, which the ledger refuses to write over it.
	refused := member
	refused.RunnerName += "-other"

	if _, err := l.fillMemberTarget(t.Context(), refused); !errors.Is(err, alloc.ErrConflict) {
		t.Fatalf("recording its target: %v, want ErrConflict, so this stages nothing", err)
	}

	l.retirePoolMember(t.Context(), refused)

	if here.asked != 0 || there.asked != 0 || len(r.asked) != 0 {
		t.Errorf("asked its tier's target %d, its own %d and its node %d, want nobody",
			here.asked, there.asked, len(r.asked))
	}

	if now, err := r.a.PoolRunnerByLease(t.Context(), member.LeaseID); err != nil ||
		now.Status != alloc.PoolRunnerRetiring || now.GitHubTarget != "" {
		t.Errorf("the member is %+v, %v, want it retiring still, with no target", now, err)
	}
}

// A COMPLETION ASKS ITS OWN REGISTRY where its runner's target is served no more: the job is over.
func TestACompletionOfATargetNoLongerServedIsSettled(t *testing.T) {
	t.Parallel()

	here := &targetRegistry{}
	r := &holderRunner{target: "gone"}
	l := holderListener(t, r, WithRunnerRegistry(here), WithGitHubTarget("acme"),
		withRegistries(func(string) RunnerRegistry { return nil }))
	member := retiredMember(t, l, r.a)

	lease, err := r.a.Lease(t.Context(), member.LeaseID)
	if err != nil {
		t.Fatal(err)
	}

	job := dispatch.Job{RequestID: member.LaunchRequestID, RunnerName: member.RunnerName, Result: "succeeded"}
	if err := l.destroyCompleted(t.Context(), job, lease, alloc.PhaseDone); err != nil || here.asked != 1 || len(r.asked) != 1 {
		t.Errorf("settled with %v, asking its registry %d times and its node %d, want none, one and one",
			err, here.asked, len(r.asked))
	}
}

type withdrawingProvisioner struct {
	*fakeProvisioner
	at targetRegistry
}

func (p *withdrawingProvisioner) RemoveRunner(ctx context.Context, id int64, name string) (int64, error) {
	return p.at.RemoveRunner(ctx, id, name)
}

// THE SERVER FINDS THAT TARGET, as its path is spelled now, for a tier that has moved to another.
func TestAServerWithdrawsAMovedTiersRunnerWhereItIsRegistered(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		idle := func() *withdrawingProvisioner {
			return &withdrawingProvisioner{fakeProvisioner: &fakeProvisioner{newSession: func(string) Session {
				return &fakeSession{longPoll: 50 * time.Second, stats: &Statistics{}}
			}}}
		}
		now, before := idle(), idle()

		moved := tier("billet-2vcpu-moved")
		moved.Target = "now"
		r := &holderRunner{target: "Acme-Before"}
		r.a = newAllocator(t, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, []config.Tier{moved})
		member := retiredMember(t, NewListener(r.a, moved.Label, &fakeSession{}, WithRunner(r)), r.a)

		ctx, stop := context.WithCancel(t.Context())
		done := make(chan error, 1)
		s := New(r.a, now, []config.Tier{moved}, "owner", slog.New(slog.DiscardHandler), WithNodeRunner(r), WithTargets(
			Target{Config: config.GitHubTarget{Name: "now", Org: "acme-now"}, Provisioner: now},
			Target{Config: config.GitHubTarget{Name: "before", Org: "acme-before"}, Provisioner: before}))

		go func() { done <- s.Run(ctx) }()
		time.Sleep(time.Minute)
		synctest.Wait()
		stop()

		if err := <-done; err != nil {
			t.Fatal(err)
		}

		if now.at.asked != 0 || before.at.asked != 1 || len(r.asked) != 1 {
			t.Errorf("asked the tier's target %d times, the runner's %d and its node %v, want none, one and one of %s",
				now.at.asked, before.at.asked, r.asked, member.LeaseID)
		}
	})
}

// A NODE OUT OF REACH FOR LONG IS SAID ONCE, with the machine to end, and again only after it answered.
func TestARetirementOutOfReachForLongSaysWhatToEnd(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		r := &holderRunner{holder: dispatch.ErrHolderUnavailable}
		l := holderListener(t, r, WithLogger(slog.New(slog.NewTextHandler(&out, nil))))
		member := retiredMember(t, l, r.a)

		said := func() int {
			l.retirePoolMember(t.Context(), member)

			return strings.Count(out.String(), "instance="+provider.InstanceName(member.LeaseID))
		}
		for _, c := range []struct {
			after time.Duration
			want  int
		}{{0, 0}, {outOfReachReport - time.Second, 0}, {time.Second, 1}, {time.Hour, 1}} {
			time.Sleep(c.after)
			if got := said(); got != c.want {
				t.Fatalf("said it %d times %s later, want %d", got, c.after, c.want)
			}
		}

		// A FAILURE THAT IS NO ANSWER OF ITS HOLDER'S does not say it again.
		r.holder = errors.New("GitHub answered 502")
		said()
		r.holder = dispatch.ErrHolderUnavailable
		time.Sleep(outOfReachReport)
		if got := said(); got != 1 {
			t.Errorf("said it %d times after another failure, want once", got)
		}

		// CUSTODY AND GITHUB'S WORD THAT IT IS BUSY END THE WAIT, so the next one is measured from its own start.
		for i, answer := range []error{dispatch.ErrCustody, ErrRunnerBusy} {
			r.holder = answer
			said()
			r.holder = dispatch.ErrHolderUnavailable
			said()
			time.Sleep(outOfReachReport)
			if got := said(); got != i+2 {
				t.Errorf("said it %d times once out of reach again after %v, want %d", got, answer, i+2)
			}
		}

		// AND ITS END LEAVES NOTHING of it.
		r.holder = nil
		said()
		if len(l.outOfReach) != 0 || len(l.gone) != 0 {
			t.Errorf("still remembers %v and %v once it is forgotten", l.outOfReach, l.gone)
		}
	})
}

// A LAUNCH ITS NODE SAID STARTED NOTHING gives its room back at once: the plane keeps no holder for it,
// so a destroy bound to one would answer that it cannot be asked.
func TestAFailedLaunchsRegistrationHoldsNoRoom(t *testing.T) {
	t.Parallel()

	here := &targetRegistry{}
	r := &holderRunner{holder: dispatch.ErrHolderUnavailable, fails: errors.New("started, then confirmed destroyed")}
	l := holderListener(t, r, WithRunnerRegistry(here))
	here.err = errors.New("GitHub answered 502")

	if err := l.reconcilePool(t.Context(), 1); err != nil {
		t.Fatal(err)
	}

	held, err := r.a.PoolRunners(t.Context(), l.tier)
	if err != nil || len(held) != 1 {
		t.Fatalf("the pool holds %v, %v while its withdrawal fails, want it kept", held, err)
	}

	// ITS RETRY KNOWS NOTHING RUNS, though no node can be asked.
	here.err = nil
	l.retirePoolMember(t.Context(), held[0])

	runners, err := r.a.PoolRunners(t.Context(), l.tier)
	if err != nil || len(runners) != 0 {
		t.Errorf("the pool holds %v, %v, want none", runners, err)
	}
	if _, err := r.a.Lease(t.Context(), held[0].LeaseID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Errorf("its lease answers %v, want it released", err)
	}
	if here.asked != 2 || r.plain != 1 || len(r.asked) != 0 {
		t.Errorf("withdrew it %d times, and asked %d by request and %v by holder, want two, one and none",
			here.asked, r.plain, r.asked)
	}
	if len(l.gone) != 0 {
		t.Errorf("still remembers %v once it is forgotten", l.gone)
	}
}

// A ROW LEFT BY A LEASE THAT IS OVER goes, though its runner's target is served no more.
func TestARowWhoseLeaseIsOverIsForgottenWithoutItsTarget(t *testing.T) {
	t.Parallel()

	r := &holderRunner{target: "gone"}
	l := holderListener(t, r, WithRunnerRegistry(&targetRegistry{}), WithGitHubTarget("acme"),
		withRegistries(func(string) RunnerRegistry { return nil }))
	member := retiredMember(t, l, r.a)

	lease, err := r.a.Lease(t.Context(), member.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.a.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseDone); err != nil {
		t.Fatal(err)
	}

	l.retirePoolMember(t.Context(), member)

	if runners, err := r.a.PoolRunners(t.Context(), l.tier); err != nil || len(runners) != 0 {
		t.Errorf("the pool holds %v, %v, want its row gone", runners, err)
	}
}

// A MACHINE ITS NODE ENDED, whose room could not be released then, waits for no holder: the plane
// dropped it on that answer.
func TestAMachineProvedGoneWaitsForNoHolder(t *testing.T) {
	t.Parallel()

	ctx, stop := context.WithCancel(t.Context())
	r := &holderRunner{ends: stop}
	l := holderListener(t, r, WithRunnerRegistry(&targetRegistry{}))
	member := retiredMember(t, l, r.a)

	l.retirePoolMember(ctx, member)

	if _, err := r.a.Lease(t.Context(), member.LeaseID); err != nil {
		t.Fatalf("its lease answers %v, want its release to have failed", err)
	}

	r.holder = dispatch.ErrHolderUnavailable
	l.retirePoolMember(t.Context(), member)

	if _, err := r.a.Lease(t.Context(), member.LeaseID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Errorf("its lease answers %v, want it released", err)
	}
	if len(r.asked) != 1 || r.plain != 1 {
		t.Errorf("asked %v by holder and %d by request, want one of each", r.asked, r.plain)
	}
	if len(l.gone) != 0 {
		t.Errorf("still remembers %v once it is forgotten", l.gone)
	}
}

// WHAT A FAILED LAUNCH PROVED OUTLIVES A LEDGER THAT FAILS IT THERE: its row is still an idle member's,
// whose retirement then waits for no holder.
func TestAFailedLaunchIsProvedGoneThoughItsRowCannotBeRead(t *testing.T) {
	t.Parallel()

	r := &holderRunner{holder: dispatch.ErrHolderUnavailable, fails: errors.New("started, then confirmed destroyed")}
	l := holderListener(t, r, WithRunnerRegistry(&targetRegistry{}))
	grace := l.releaseGrace
	l.releaseGrace = time.Nanosecond

	if err := l.reconcilePool(t.Context(), 1); err != nil {
		t.Fatal(err)
	}

	held, err := r.a.PoolRunners(t.Context(), l.tier)
	if err != nil || len(held) != 1 || held[0].Status != alloc.PoolRunnerIdle {
		t.Fatalf("the pool holds %v, %v, want its row still idle", held, err)
	}

	l.releaseGrace = grace
	if err := r.a.RetirePoolRunner(t.Context(), held[0].LeaseID); err != nil {
		t.Fatal(err)
	}
	l.retirePoolMember(t.Context(), held[0])

	if _, err := r.a.Lease(t.Context(), held[0].LeaseID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Errorf("its lease answers %v, want it released", err)
	}
	if len(r.asked) != 0 {
		t.Errorf("asked %v by holder, want none", r.asked)
	}
}

// AN ORDINARY FAILED LAUNCH, which registered nothing, leaves nothing remembered.
func TestAFailedLaunchWithNoRunnerIsForgotten(t *testing.T) {
	t.Parallel()

	r := &holderRunner{unregistered: true, fails: errors.New("no image")}
	l := holderListener(t, r)

	if err := l.reconcilePool(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if len(l.gone) != 0 {
		t.Errorf("still remembers %v, want nothing", l.gone)
	}
}

// RETIREMENTS RUN BESIDE EACH OTHER, a failed launch's on its own goroutine and the pool's on the poll's:
// a race run finds what they share unguarded.
func TestRetirementsRunBesideEachOther(t *testing.T) {
	t.Parallel()

	r := &holderRunner{}
	l := holderListener(t, r, WithRunnerRegistry(&targetRegistry{}))
	if err := l.reconcilePool(t.Context(), 4); err != nil {
		t.Fatal(err)
	}

	members, err := r.a.PoolRunners(t.Context(), l.tier)
	if err != nil || len(members) != 4 {
		t.Fatalf("the pool holds %v, %v, want four", members, err)
	}

	for _, answer := range []error{dispatch.ErrHolderUnavailable, dispatch.ErrCustody, dispatch.ErrHolderUnavailable,
		ErrRunnerBusy, dispatch.ErrHolderUnavailable, nil} {
		r.holder = answer

		var wg sync.WaitGroup
		for i := range members {
			if err := r.a.RetirePoolRunner(t.Context(), members[i].LeaseID); err != nil && answer != nil {
				t.Logf("claim again: %v", err)
			}
			wg.Go(func() { l.retirePoolMember(t.Context(), members[i]) })
		}
		wg.Wait()
	}

	if left, err := r.a.PoolRunners(t.Context(), l.tier); err != nil || len(left) != 0 {
		t.Errorf("the pool holds %v, %v, want every member retired", left, err)
	}
	if len(l.outOfReach) != 0 || len(l.gone) != 0 {
		t.Errorf("still remembers %v and %v", l.outOfReach, l.gone)
	}
}

// AND WHAT THEY SHARE IS LOCKED AT EVERY TOUCH, which a retirement's own writes to the ledger put too
// far apart for the race detector to see.
func TestWhatRetirementsRememberIsLocked(t *testing.T) {
	t.Parallel()

	l := holderListener(t, &holderRunner{})

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 200 {
				l.longOutOfReach("lease")
				l.provedGone("lease")
				l.isProvedGone("lease")
				l.answered("lease")
				l.forgetRetired("lease")
			}
		})
	}
	wg.Wait()

	if len(l.outOfReach) != 0 || len(l.gone) != 0 {
		t.Errorf("%v are out of reach and %v gone, want none", l.outOfReach, l.gone)
	}
}

// THE LEASE'S EPOCH IS THE FENCE, so the one it holds is what its node is asked under.
func TestARetirementNamesItsLeasesEpoch(t *testing.T) {
	t.Parallel()

	r := &holderRunner{}
	l := holderListener(t, r)
	held := &alloc.Lease{ID: "lease", Node: "node", Epoch: 7}

	if err := l.destroyRetired(t.Context(), dispatch.Job{RequestID: 3}, held); err != nil {
		t.Fatal(err)
	}
	if want := []string{holderAsk(3, "lease", "node", 7, alloc.PhaseDone, "")}; !slices.Equal(r.asked, want) {
		t.Errorf("asked %v, want %v", r.asked, want)
	}
}
