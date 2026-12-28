package nodeplane

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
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
		"draining":               {&nodeapi.CommandResult{Error: "draining", Draining: true}, true, func(l HostLaunches) time.Time { return l.Heard }},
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
			for _, label := range p.launchTiersForTest() {
				tiers[label] = p.Launches(label)["n1"]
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
			// A HOST THAT ANSWERED IS HEARD, and only one that did.
			said := 0
			if name == "draining" {
				said++
			}
			for _, at := range []time.Time{got.Carried, got.Refused, got.Silent} {
				if !at.IsZero() {
					said++
				}
			}

			if got.Open != 0 || got.Heard.IsZero() != (tc.answer == nil) || said != 1 || tc.want(got).IsZero() {
				t.Errorf("recorded %+v", got)
			}
		})
	}
}

// launchTiersForTest is every tier the record holds.
func (p *Plane) launchTiersForTest() []string {
	p.launches.mu.Lock()
	defer p.launches.mu.Unlock()

	return slices.Collect(maps.Keys(p.launches.at))
}

// unfencedRegistrar is a ledger that cannot advance a launch's fence.
type unfencedRegistrar struct{ recordingRegistrar }

func (*unfencedRegistrar) BumpDispatch(context.Context, string) (int64, error) {
	return 0, errors.New("the ledger is busy")
}

// A LAUNCH THAT NEVER REACHED THE QUEUE was sent to nobody, however long that took.
func TestALaunchNeverQueuedIsNotRecorded(t *testing.T) {
	t.Parallel()

	p := testPlane(t, WithRegistrar(&unfencedRegistrar{}))
	if _, err := p.Register(t.Context(), archNode("n1-1", config.ArchARM64)); err != nil {
		t.Fatalf("register: %v", err)
	}

	if err := p.NewRunner().Launch(t.Context(), testLease(), dispatch.Job{RequestID: 7}); !errors.Is(err, ErrNoNode) {
		t.Fatalf("Launch = %v, want ErrNoNode", err)
	}

	if tiers := p.launchTiersForTest(); len(tiers) != 0 {
		t.Errorf("a launch nobody was sent is recorded under %v", tiers)
	}
}

// A HOST THAT ANSWERS LATE HAS NOT STOPPED, and says so of the launch it was silent on.
func TestALateAnswerIsRecorded(t *testing.T) {
	t.Parallel()

	for name, late := range map[string]nodeapi.CommandResult{
		"carried out": {OK: true}, "refused": {}, "draining": {Draining: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := testPlane(t, WithRegistrar(&recordingRegistrar{}), WithCommandTimeout(500*time.Millisecond))
			if _, err := p.Register(t.Context(), archNode("n1-1", config.ArchARM64)); err != nil {
				t.Fatalf("register: %v", err)
			}

			launched := make(chan error, 1)
			go func() {
				launched <- p.NewRunner().Launch(t.Context(), testLease(), dispatch.Job{RequestID: 7})
			}()
			waitForQueued(t, p, "n1")

			cmd, took, err := p.Poll(t.Context(), "n1", "n1-1")
			if err != nil || !took {
				t.Fatalf("poll: %t, %v", took, err)
			}
			if err := <-launched; !errors.Is(err, dispatch.ErrCustody) {
				t.Fatalf("the launch ended %v, want custody", err)
			}

			tier := p.launchTiersForTest()[0]
			silent := p.Launches(tier)["n1"].Silent

			late.ID = cmd.ID
			if err := p.Result("n1", "n1-1", late); err != nil && !errors.Is(err, ErrTakeCustody) {
				t.Fatalf("result: %v", err)
			}

			got := p.Launches(tier)["n1"]
			if silent.IsZero() || !got.Heard.After(silent) || !got.Silent.Equal(silent) || got.Open != 0 ||
				got.Carried.IsZero() == late.OK || got.Refused.IsZero() != (late.OK || late.Draining) {
				t.Errorf("recorded %+v", got)
			}
		})
	}
}

// A SILENCE IS SAID UNDER THE LOCK THE HOST'S ANSWER WAITS FOR, so an answer that came just
// after it is the later word, whenever the launch's own caller runs again.
func TestASilenceIsRecordedBeforeItsLateAnswer(t *testing.T) {
	t.Parallel()

	p := testPlane(t, WithRegistrar(&recordingRegistrar{}))
	if _, err := p.Register(t.Context(), archNode("n1-1", config.ArchARM64)); err != nil {
		t.Fatalf("register: %v", err)
	}

	lease, tier := testLease(), &nodeapi.TierSpec{Label: "linux"}
	pend := &pending{cmd: nodeapi.Command{ID: "c1", Kind: nodeapi.CommandLaunch, Lease: lease, Tier: tier, RequestID: 7},
		done: make(chan nodeapi.CommandResult, 1), timedOut: true, delivered: true, incarnation: "n1-1",
		answered: p.launchSent(tier.Label, "n1")}

	p.mu.Lock()
	n := p.nodes["n1"]
	n.inflight[pend.cmd.ID] = pend
	p.mu.Unlock()

	// ITS CALLER HAS NOT RUN AGAIN when the host answers.
	if _, err := p.settle(n, pend, errors.New("no answer")); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("settle = %v, want custody", err)
	}
	if err := p.Result("n1", "n1-1", nodeapi.CommandResult{ID: "c1", OK: true}); err != nil &&
		!errors.Is(err, ErrTakeCustody) {
		t.Fatalf("result: %v", err)
	}
	pend.told(launchUntaken)

	if got := p.Launches("linux")["n1"]; got.Silent.IsZero() || !got.Carried.After(got.Silent) || got.Open != 0 {
		t.Errorf("recorded %+v, want the answer after the silence", got)
	}
}

// AN ANSWER THAT CAME AFTER ITS HOST WAS FORGOTTEN is recorded, with nothing open for it.
func TestALateAnswerBringsItsHostBack(t *testing.T) {
	t.Parallel()

	p := testPlane(t)
	p.launchSent("linux", "n1")(launchUntaken)

	if got := p.Launches("linux"); len(got) != 0 {
		t.Fatalf("a launch that said nothing left %+v", got)
	}

	p.launchAnsweredLate("linux", "n1", launchCarried)

	if got := p.Launches("linux")["n1"]; got.Carried.IsZero() || got.Heard.IsZero() || got.Open != 0 {
		t.Errorf("recorded %+v, want the launch it carried out", got)
	}
}

// WHAT THE PLANE SAYS FOR A HOST IT HAS FORGOTTEN is not that host's answer: it took no
// command and was silent.
func TestAHostForgottenWithALaunchQueuedWasSilent(t *testing.T) {
	t.Parallel()

	var clock struct {
		sync.Mutex
		at time.Time
	}

	clock.at = time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)

	p := testPlane(t, WithRegistrar(&recordingRegistrar{}))
	p.now = func() time.Time {
		clock.Lock()
		defer clock.Unlock()

		return clock.at
	}

	if _, err := p.Register(t.Context(), archNode("n1-1", config.ArchARM64)); err != nil {
		t.Fatalf("register: %v", err)
	}

	launched := make(chan error, 1)
	go func() { launched <- p.NewRunner().Launch(t.Context(), testLease(), dispatch.Job{RequestID: 7}) }()
	waitForQueued(t, p, "n1")

	clock.Lock()
	clock.at = clock.at.Add(p.staleAfter() + time.Minute)
	clock.Unlock()

	p.mu.Lock()
	p.expireStaleLocked()
	p.mu.Unlock()

	if err := <-launched; err == nil {
		t.Fatal("a launch no host took succeeded")
	}

	got := p.Launches(p.launchTiersForTest()[0])["n1"]
	if got.Silent.IsZero() || !got.Heard.IsZero() || got.Open != 0 {
		t.Errorf("recorded %+v, want silence alone", got)
	}
}

// HOSTS COME AND GO, and one that has answered nothing for an hour is forgotten.
func TestAHostLongSilentIsForgotten(t *testing.T) {
	t.Parallel()

	p := testPlane(t)
	at := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return at }

	p.launchSent("linux", "answered")(launchCarried)
	open := p.launchSent("linux", "open")

	at = at.Add(launchesKeptFor + time.Second)

	// THOUGH NOTHING MORE IS LAUNCHED.
	if got := p.Launches("linux"); len(got) != 1 || got["open"].Open != 1 {
		t.Errorf("the record holds %+v, want the open one alone", got)
	}

	open(launchCarried)

	if got := p.Launches("linux")["open"]; got.Open != 0 || !got.Carried.Equal(at) {
		t.Errorf("the launch that was open ended as %+v", got)
	}
}

// BenchmarkLaunches is how long a read keeps the record from a dispatch.
func BenchmarkLaunches(b *testing.B) {
	p := &Plane{now: time.Now}
	for i := range 1000 {
		p.launchSent("linux", fmt.Sprintf("n%d", i))(launchCarried)
	}

	for b.Loop() {
		p.Launches("linux")
	}
}
