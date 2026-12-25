package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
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
		// renewed is whether this listener still renews the lease.
		renewed bool
		// said is what the log names, once however often the retirement is retried.
		said string
	}{
		"its host confirms": {bound: true},
		"its host cannot be asked": {bound: true, answer: fmt.Errorf("%w: not registered", dispatch.ErrCustody), held: true,
			said: "could not be proved gone"},
		"its host does not answer": {bound: true, answer: errors.New("did not answer"), held: true,
			renewed: true},
		"no host is recorded, all confirm": {},
	} {
		t.Run(name, func(t *testing.T) {
			tiers := []config.Tier{tier("billet-4vcpu-a")}
			a := newAllocator(t, alloc.Limits{MaxVCPU: 32, MaxMemory: 256 * config.GiB}, tiers)
			runner := &hostDestroyer{answer: tc.answer}
			registry := &fakeRunnerRegistry{}
			var logged bytes.Buffer
			l := NewListener(a, tiers[0].Label, &fakeSession{}, WithRunner(runner), WithRunnerRegistry(registry),
				WithLogger(slog.New(slog.NewTextHandler(&logged, nil))))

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

			// WHO RENEWS IT NOW: a host that failed is asked again under this listener's lease,
			// and one in custody is left to its holder, or to the reaper's quarantine.
			l.mu.Lock()
			_, renewed := l.running[11]
			l.mu.Unlock()
			if renewed != tc.renewed {
				t.Errorf("the listener renews the lease: %v, want %v", renewed, tc.renewed)
			}

			if tc.said != "" {
				l.retirePoolMember(t.Context(), member)
				if n := strings.Count(logged.String(), tc.said); n != 1 || !strings.Contains(logged.String(), want) {
					t.Errorf("a retirement held twice was reported %d times, want once naming %s:\n%s", n, want,
						logged.String())
				}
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

// A LAUNCH REFUSED BEFORE ANY HOST TOOK IT ASKS NO HOST (#2624): nothing started, so its
// lease ends in the pass that heard the refusal, as a node's planned restart needs (#2623).
func TestALaunchNoHostTookIsReleasedWithoutAskingOne(t *testing.T) {
	t.Parallel()

	for name, refusal := range map[string]string{
		"its host withdrew":          `node "a" withdrew before taking this command, so nothing started`,
		"its host is not registered": `lease x is pinned to node "a", which is not registered`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tiers := []config.Tier{tier("billet-4vcpu-a")}
			a := newAllocator(t, alloc.Limits{MaxVCPU: 32, MaxMemory: 256 * config.GiB}, tiers)
			runner := &hostDestroyer{answer: errors.New("a host was asked")}
			l := NewListener(a, tiers[0].Label, &fakeSession{}, WithRunner(runner),
				WithRunnerRegistry(&fakeRunnerRegistry{}))
			lease := holdRunning(t, l, a, tiers[0].Label, 11)

			if _, err := l.launchSettled(t.Context(), lease, dispatch.Job{RequestID: 11}, errors.New(refusal)); err != nil {
				t.Fatalf("launchSettled: %v", err)
			}

			if len(runner.asked) != 0 {
				t.Errorf("hosts were asked: %q", runner.asked)
			}
			if q, err := a.Quiescence(t.Context()); err != nil || len(q.Outstanding) != 0 {
				t.Errorf("the refused launch still holds %+v, %v", q.Outstanding, err)
			}
		})
	}
}
