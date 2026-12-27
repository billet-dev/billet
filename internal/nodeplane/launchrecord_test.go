package nodeplane

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// WHAT EACH END OF A LAUNCH SAYS OF ITS HOST: one that never answers is silent whether it
// took the command or not, and one that drains says nothing against it.
func TestALaunchsEndIsRecordedAgainstItsHost(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		// answer is what the host answers, nil for nothing, and taken whether it took it.
		answer *nodeapi.CommandResult
		taken  bool
		want   func(HostLaunches) time.Time
	}{
		"carried out":            {&nodeapi.CommandResult{OK: true}, true, func(l HostLaunches) time.Time { return l.Carried }},
		"refused":                {&nodeapi.CommandResult{Error: "no room"}, true, func(l HostLaunches) time.Time { return l.Refused }},
		"held in custody":        {&nodeapi.CommandResult{Error: "unsure", Custody: true}, true, func(l HostLaunches) time.Time { return l.Refused }},
		"draining":               {&nodeapi.CommandResult{Error: "draining", Draining: true}, true, nil},
		"taken and not answered": {nil, true, func(l HostLaunches) time.Time { return l.Silent }},
		"never taken":            {nil, false, func(l HostLaunches) time.Time { return l.Silent }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			timeout := 5 * time.Second
			if tc.answer == nil {
				timeout = 500 * time.Millisecond
			}

			p := testPlane(t, WithRegistrar(&recordingRegistrar{}), WithCommandTimeout(timeout))
			if _, err := p.Register(t.Context(), archNode("n1-1", config.ArchARM64)); err != nil {
				t.Fatalf("register: %v", err)
			}

			launched := make(chan error, 1)
			go func() {
				launched <- p.NewRunner().Launch(t.Context(), testLease(), dispatch.Job{RequestID: 7})
			}()
			waitForQueued(t, p, "n1")

			tiers := map[string]HostLaunches{}
			for key := range p.launchKeysForTest() {
				tiers[key.tier] = p.Launches(key.tier)["n1"]
			}
			if len(tiers) != 1 {
				t.Fatalf("a queued launch is recorded for %d tiers, want 1", len(tiers))
			}

			var tier string
			for label, l := range tiers {
				tier = label
				if l != (HostLaunches{Open: 1}) {
					t.Errorf("a queued launch reads %+v, want it open", l)
				}
			}

			if tc.taken {
				cmd, took, err := p.Poll(t.Context(), "n1", "n1-1")
				if err != nil || !took {
					t.Fatalf("poll: %t, %v", took, err)
				}

				if tc.answer != nil {
					tc.answer.ID = cmd.ID
					if err := p.Result("n1", "n1-1", *tc.answer); err != nil {
						t.Fatalf("result: %v", err)
					}
				}
			}

			if err := <-launched; (err == nil) != (tc.answer != nil && tc.answer.OK) ||
				errors.Is(err, context.Canceled) {
				t.Fatalf("the launch ended %v", err)
			}

			got := p.Launches(tier)["n1"]
			if tc.want == nil {
				if got != (HostLaunches{}) {
					t.Errorf("recorded %+v, want nothing", got)
				}

				return
			}

			said := 0
			for _, at := range []time.Time{got.Carried, got.Refused, got.Silent} {
				if !at.IsZero() {
					said++
				}
			}

			if got.Open != 0 || said != 1 || tc.want(got).IsZero() {
				t.Errorf("recorded %+v", got)
			}
		})
	}
}

// launchKeysForTest is every tier and host the record holds.
func (p *Plane) launchKeysForTest() map[launchKey]bool {
	p.launches.mu.Lock()
	defer p.launches.mu.Unlock()

	out := map[launchKey]bool{}
	for key := range p.launches.at {
		out[key] = true
	}

	return out
}
