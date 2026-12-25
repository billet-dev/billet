package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
)

const everyHost = "(every host)"

// hostDestroyer records what each destroy asked: everyHost, or one host by name.
type hostDestroyer struct {
	fakeRunner

	asked  []string
	answer error
}

func (h *hostDestroyer) Destroy(context.Context, int64) error {
	h.asked = append(h.asked, everyHost)

	return h.answer
}

func (h *hostDestroyer) DestroyOn(_ context.Context, _ int64, host string) error {
	h.asked = append(h.asked, host)

	return h.answer
}

// A RETIREMENT ASKS THE HOST ITS LEASE RECORDS, all of them only where it records none
// (#2624), and gives the capacity back only on that host's word.
func TestARetirementAsksOnlyTheHostItsLeaseRecords(t *testing.T) {
	for name, tc := range map[string]struct {
		bound bool
		// answer is what the hosts asked say.
		answer error
		held   bool
	}{
		"its host confirms":                {bound: true},
		"its host cannot be asked":         {bound: true, answer: fmt.Errorf("%w: not registered", dispatch.ErrCustody), held: true},
		"its host does not answer":         {bound: true, answer: errors.New("did not answer"), held: true},
		"no host is recorded, all confirm": {},
	} {
		t.Run(name, func(t *testing.T) {
			tiers := []config.Tier{tier("billet-4vcpu-a")}
			a := newAllocator(t, alloc.Limits{MaxVCPU: 32, MaxMemory: 256 * config.GiB}, tiers)
			runner := &hostDestroyer{answer: tc.answer}
			registry := &fakeRunnerRegistry{}
			l := NewListener(a, tiers[0].Label, &fakeSession{}, WithRunner(runner), WithRunnerRegistry(registry))

			lease := holdRunning(t, l, a, tiers[0].Label, 11)
			want := everyHost
			if tc.bound {
				want = lease.TargetNode
				if err := a.Bind(t.Context(), lease.ID, lease.Epoch, want); err != nil {
					t.Fatalf("Bind: %v", err)
				}
			}

			member := alloc.PoolRunner{LeaseID: lease.ID, Tier: tiers[0].Label, LaunchRequestID: 11,
				RunnerName: "billet-" + lease.ID}
			if err := a.RegisterPoolRunner(t.Context(), member); err != nil {
				t.Fatalf("RegisterPoolRunner: %v", err)
			}
			if err := a.RetirePoolRunner(t.Context(), lease.ID); err != nil {
				t.Fatalf("RetirePoolRunner: %v", err)
			}

			l.retirePoolMember(t.Context(), member)

			if !slices.Equal(runner.asked, []string{want}) {
				t.Fatalf("the hosts asked are %q, want only %q", runner.asked, want)
			}

			// WITHDRAWN FROM GITHUB FIRST, whichever host is asked.
			if !slices.Equal(registry.names, []string{member.RunnerName}) {
				t.Errorf("the registrations removed are %q, want %q", registry.names, member.RunnerName)
			}

			after, err := a.Lease(t.Context(), lease.ID)
			open := err == nil && after.Phase != alloc.PhaseDone && after.Phase != alloc.PhaseFailed
			if err != nil && !errors.Is(err, alloc.ErrLeaseNotFound) {
				t.Fatalf("Lease: %v", err)
			}
			if open != tc.held {
				t.Errorf("the lease is open: %v, want %v", open, tc.held)
			}

			members, err := a.PoolRunners(t.Context(), tiers[0].Label)
			if err != nil || (len(members) == 1) != tc.held {
				t.Errorf("the pool is %+v, %v, want its member kept: %v", members, err, tc.held)
			}
		})
	}
}
