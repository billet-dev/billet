package nodeplane

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/nodeapi"
)

func registerAtWire(t *testing.T, p *Plane, name string, version int) {
	t.Helper()

	if _, err := p.Register(t.Context(), nodeapi.RegisterRequest{
		Version: version, Node: name, Provider: config.ProviderDocker,
		Deployment: deployment, Incarnation: name + "-1", VCPU: 8, Memory: 32 * config.GiB,
	}); err != nil {
		t.Fatalf("register %s: %v", name, err)
	}
}

// A RUNNING JOB'S USAGE IS ASKED OF ITS NODE AND ANSWERED AS IT SAID (#1765): the command
// names the lease, and the node's answer comes back whole.
func TestARunningJobsUsageIsAskedOfItsNode(t *testing.T) {
	t.Parallel()

	p := testPlane(t, WithClock(newTestClock().now), WithCommandTimeout(time.Hour))
	p.SetPollWindowForTest(50 * time.Millisecond)
	registerAtWire(t, p, "holder", nodeapi.VersionLiveUsage)

	type answer struct {
		res nodeapi.UsageReadResult
		err error
	}
	answers := make(chan answer, 1)
	go func() {
		res, err := p.ReadJobUsage(t.Context(), "holder", nodeapi.UsageReadSpec{Lease: "lease-1"})
		answers <- answer{res, err}
	}()
	waitFor(t, "the usage read", func() bool { return p.QueuedForTest("holder") == 1 })

	cmd := pollOne(t, p)
	if cmd.Kind != nodeapi.CommandReadUsage || cmd.UsageRead == nil || cmd.UsageRead.Lease != "lease-1" {
		t.Fatalf("the node was given %+v, want a usage read of lease-1", cmd)
	}
	sent := nodeapi.UsageReadResult{Measuring: true, IntervalMillis: 1000, Samples: 3, Series: []byte{1, 2, 3}}
	if err := p.Result("holder", "holder-1", nodeapi.CommandResult{ID: cmd.ID, OK: true, Usage: &sent}); err != nil {
		t.Fatalf("report the usage read: %v", err)
	}

	got := <-answers
	if got.err != nil {
		t.Fatalf("ReadJobUsage: %v", got.err)
	}
	if !got.res.Measuring || got.res.Samples != 3 || !bytes.Equal(got.res.Series, sent.Series) {
		t.Errorf("answered %+v, want the node's %+v", got.res, sent)
	}
}

// A NODE BELOW VersionLiveUsage IS NEVER ASKED, and the reader is told it is too old, which
// is could-not-tell; an unregistered node is ErrNoNode.
func TestANodeTooOldForALiveUsageReadIsNotAsked(t *testing.T) {
	t.Parallel()

	p := testPlane(t, WithClock(newTestClock().now), WithCommandTimeout(time.Hour))
	registerAtWire(t, p, "old", nodeapi.VersionLiveUsage-1)

	// A DEADLINE OF ITS OWN, so a plane that queued the read fails here rather than waiting out
	// its command's hour.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := p.ReadJobUsage(ctx, "old", nodeapi.UsageReadSpec{Lease: "lease-1"})
	if !errors.Is(err, ErrNodeTooOld) {
		t.Fatalf("a node at wire %d answered %v, want ErrNodeTooOld", nodeapi.VersionLiveUsage-1, err)
	}
	if n := p.QueuedForTest("old"); n != 0 {
		t.Errorf("%d commands queued for a node too old to be asked, want none", n)
	}

	if _, err := p.ReadJobUsage(t.Context(), "nobody", nodeapi.UsageReadSpec{Lease: "lease-1"}); !errors.Is(err, ErrNoNode) {
		t.Errorf("an unregistered node answered %v, want ErrNoNode", err)
	}
}

// A USAGE READ IS GIVEN PAST A LAUNCH HELD BACK: it touches no lease and names no request, as a
// log read does, so a viewer's read never waits out a destroy and its launch.
func TestAUsageReadIsGivenPastALaunchHeldBack(t *testing.T) {
	t.Parallel()

	p := testPlane(t, WithClock(newTestClock().now), WithCommandTimeout(time.Hour))
	p.SetPollWindowForTest(50 * time.Millisecond)
	registerAtWire(t, p, "holder", nodeapi.Version)

	// Each is answered only when the test ends, so what they return is not read.
	ended := make(chan error, 3)
	queue := func(what string, f func() error) {
		t.Helper()

		before := p.QueuedForTest("holder")
		go func() { ended <- f() }()
		waitFor(t, what, func() bool { return p.QueuedForTest("holder") == before+1 })
	}
	queue("the destroy", func() error { return p.NewRunner().Destroy(t.Context(), 7) })
	destroy := pollOne(t, p)
	queue("the launch", func() error {
		return p.NewRunner().Launch(t.Context(), testLease(), dispatch.Job{RequestID: 7})
	})
	queue("a usage read", func() error {
		_, err := p.ReadJobUsage(t.Context(), "holder", nodeapi.UsageReadSpec{Lease: "lease-1"})

		return err
	})

	if read := pollOne(t, p, destroy.ID); read.Kind != nodeapi.CommandReadUsage {
		t.Fatalf("a poll with request 7's launch held back was given %+v, want the usage read", read)
	}
}

// A NODE THAT ANSWERS A FAILURE, OR NOTHING, IS COULD-NOT-TELL, never a series of nothing.
func TestALiveUsageReadAnsweredWithNothingIsAnError(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		result nodeapi.CommandResult
		want   string
	}{
		"failed":  {nodeapi.CommandResult{Error: "busy"}, "could not read a job's usage: busy"},
		"nothing": {nodeapi.CommandResult{OK: true}, "answered a usage read with nothing"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := testPlane(t, WithClock(newTestClock().now), WithCommandTimeout(time.Hour))
			p.SetPollWindowForTest(50 * time.Millisecond)
			registerAtWire(t, p, "holder", nodeapi.Version)

			errs := make(chan error, 1)
			go func() {
				_, err := p.ReadJobUsage(t.Context(), "holder", nodeapi.UsageReadSpec{Lease: "lease-1"})
				errs <- err
			}()
			waitFor(t, "the usage read", func() bool { return p.QueuedForTest("holder") == 1 })
			cmd := pollOne(t, p)
			tc.result.ID = cmd.ID
			if err := p.Result("holder", "holder-1", tc.result); err != nil {
				t.Fatalf("report: %v", err)
			}
			if err := <-errs; err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("answered %v, want an error saying %q", err, tc.want)
			}
		})
	}
}
