package server

import (
	"context"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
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
	asked  []string
	plain  int
	// target is the one its runners are recorded on.
	target string
}

func (r *holderRunner) Launch(ctx context.Context, lease *alloc.Lease, job dispatch.Job) error {
	if err := r.a.Bind(ctx, lease.ID, lease.Epoch, lease.TargetNode); err != nil {
		return err
	}

	return r.a.RegisterPoolRunner(ctx, alloc.PoolRunner{LeaseID: lease.ID, Tier: lease.Tier,
		LaunchRequestID: job.RequestID, RunnerName: "named-by-github-" + lease.ID, GitHubTarget: r.target})
}

func (r *holderRunner) Destroy(context.Context, int64) error {
	r.plain++

	return nil
}

func (r *holderRunner) DestroyCompletedBound(_ context.Context, _ int64, result, leaseID, node string, _ int64,
	_ alloc.Phase, _ dispatch.CacheAuthority,
) error {
	r.asked = append(r.asked, leaseID+" on "+node+" with "+result)

	return r.holder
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

	l.retirePoolMember(t.Context(), member)

	if want := []string{member.LeaseID + " on " + lease.Node + " with "}; !slices.Equal(r.asked, want) || r.plain != 0 {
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

	if runners, err := r.a.PoolRunners(t.Context(), l.tier); err != nil || len(runners) != 0 {
		t.Errorf("the pool holds %v, %v once its node answered, want none", runners, err)
	}
	if got, err := r.a.Lease(t.Context(), member.LeaseID); err == nil && !got.Phase.Terminal() {
		t.Errorf("the lease is %s once its node answered, want it given back", got.Phase)
	}
}

type targetRegistry struct {
	err   error
	asked int
}

func (r *targetRegistry) RemoveRunner(context.Context, int64, string) error {
	r.asked++

	return r.err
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
