package node

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/guestagentstate"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// homeKeepingProvider is a settling backend whose sync answers apart from its settle, and whose guest
// says home of its storage, "" for a guest that serves nothing.
type homeKeepingProvider struct {
	*settlingProvider

	syncErr error
	home    string
}

func (p *homeKeepingProvider) SyncHome(context.Context, string) error {
	p.note("sync")

	return p.syncErr
}

func (p *homeKeepingProvider) DialGuest(_ context.Context, _ string, port int) (io.ReadWriteCloser, error) {
	if p.home == "" || port != guestagentstate.Port {
		return nil, provider.ErrNoGuestListener
	}

	near, far := net.Pipe()

	go func() {
		defer far.Close()

		req, err := bufio.NewReader(far).ReadString('\n')
		if err == nil && req == guestagentstate.RequestHome+"\n" {
			// THE NODE MAY HAVE CLOSED ITS END, which its answer shows.
			if _, err := io.WriteString(far, p.home); err != nil {
				return
			}
		}
	}()

	return near, nil
}

const notAnswering = `{"state":"not_answering","at":"2026-12-23T10:00:00Z"}` + "\n"

// A REMOVAL THAT KEEPS ITS HOME STOPS NOTHING WHILE THE HOME IS NOT WRITTEN BACK (#1182): it waits,
// then is refused by whether the home's storage answers, its agent never ended for a home that could
// not be written back at all and started again for one the settle could not; and one whose guest
// cannot be asked goes ahead, its home recorded unsettled.
func TestARemovalKeepsAWorkspaceWhoseHomeIsNotWrittenBack(t *testing.T) {
	t.Parallel()

	unsettled := func(why string) error { return &provider.HomeUnsettled{Why: why} }

	for name, tc := range map[string]struct {
		syncErr, settleErr, startErr error
		home                         string
		notAsked, noHome             bool
		// waits is how long a removal waits for its home: none unless said.
		waits              time.Duration
		acts, kept, reason string
		stopped            bool
		restarted, left    bool
	}{
		"written back": {acts: "sync,settle,destroy-saved", stopped: true},
		"waiting": {syncErr: unsettled(provider.UnsettledSync), waits: time.Hour, home: notAnswering,
			acts: "sync"},
		"its storage not answering": {syncErr: unsettled(provider.UnsettledSync), home: notAnswering,
			acts: "sync", kept: nodeapi.HomeKeptUnreachable},
		"too slow, its storage answering": {syncErr: unsettled(provider.UnsettledSync),
			home: `{"state":"answering"}` + "\n", acts: "sync", kept: nodeapi.HomeKeptUnsettled},
		"a guest that says nothing of its storage": {syncErr: unsettled(provider.UnsettledSync), acts: "sync",
			kept: nodeapi.HomeKeptUnsettled},
		"a guest that did not answer the sync": {syncErr: errors.New("timed out"), acts: "sync",
			kept: nodeapi.HomeKeptUnsettled},
		"lost as its agent ended": {settleErr: unsettled(provider.UnsettledSync), home: notAnswering,
			acts: "sync,settle,resume-agent", kept: nodeapi.HomeKeptUnreachable, restarted: true},
		"lost as its agent ended, which did not start again": {settleErr: unsettled(provider.UnsettledSync),
			startErr: errors.New("failed"), acts: "sync,settle,resume-agent", kept: nodeapi.HomeKeptUnsettled,
			left: true},
		"an agent that did not end, its home written back": {settleErr: unsettled(provider.UnsettledAgent),
			acts: "sync,settle,destroy-saved", stopped: true, reason: provider.UnsettledAgent},
		"a guest too old to ask": {syncErr: unsettled(provider.UnsettledTooOld),
			settleErr: unsettled(provider.UnsettledTooOld), acts: "sync,settle,destroy-saved", stopped: true,
			reason: provider.UnsettledTooOld},
		"no home": {noHome: true, syncErr: unsettled(provider.UnsettledSync), acts: "destroy-saved", stopped: true},
		"a plane that did not ask": {notAsked: true, syncErr: unsettled(provider.UnsettledSync),
			settleErr: unsettled(provider.UnsettledSync), acts: "settle,destroy-saved", stopped: true,
			reason: provider.UnsettledSync},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake, compute := aWorkspaceVMM()
			p := &homeKeepingProvider{syncErr: tc.syncErr, home: tc.home, settlingProvider: &settlingProvider{
				checkoutProvider: &checkoutProvider{fakeProvider: fake}, settleErr: tc.settleErr, startErr: tc.startErr}}
			r := settlingRunner(t, p.settlingProvider, compute)
			r.provider = p

			if r.homeWaits.lasts = tc.waits; tc.waits == 0 {
				r.homeWaits.lasts = time.Nanosecond
				// AN EARLIER ASK, since the first always waits.
				r.homeWaits.past(compute, time.Now().Add(-time.Second))
			}

			cmd := nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderDocker, KeepHome: !tc.notAsked}
			if !tc.noHome {
				cmd.Home = aNamedHome()
			}

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroySaved, cmd, false)
			if !res.OK {
				t.Fatalf("answered %s", res.Error)
			}

			if got := p.done(); got != tc.acts {
				t.Fatalf("asked the backend %q, want %q", got, tc.acts)
			}

			out := res.Workspace
			if out.HomeKept != tc.kept || out.Stopped != tc.stopped || out.HomeUnsettled != tc.reason ||
				out.AgentRestarted != tc.restarted || out.AgentNotRestarted != tc.left || out.CheckoutUnread ||
				out.CheckoutUnsaved {
				t.Fatalf("answered %+v, want kept %q stopped %t unsettled %q restarted %t left stopped %t", out,
					tc.kept, tc.stopped, tc.reason, tc.restarted, tc.left)
			}
		})
	}
}

// A REMOVAL REFUSED FOR ITS HOME IS NO DEAD END (#1182): asked again it waits afresh, and once the
// home is written back it is carried out.
func TestARemovalRefusedForItsHomeWorksWhenAskedAgain(t *testing.T) {
	t.Parallel()

	fake, compute := aWorkspaceVMM()
	p := &homeKeepingProvider{syncErr: &provider.HomeUnsettled{Why: provider.UnsettledSync}, home: notAnswering,
		settlingProvider: &settlingProvider{checkoutProvider: &checkoutProvider{fakeProvider: fake}}}
	r := settlingRunner(t, p.settlingProvider, compute)
	r.provider, r.homeWaits.lasts = p, time.Nanosecond

	ask := func() *nodeapi.WorkspaceResult {
		t.Helper()

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroySaved, nodeapi.WorkspaceCommand{
			Compute: compute, Provider: config.ProviderDocker, Home: aNamedHome(), KeepHome: true}, false)
		if !res.OK {
			t.Fatalf("answered %s", res.Error)
		}

		return res.Workspace
	}

	for round := range 2 {
		if out := ask(); out.HomeKept != "" || out.Stopped {
			t.Fatalf("round %d's first ask answered %+v, want it to wait", round, out)
		}

		if out := ask(); out.HomeKept != nodeapi.HomeKeptUnreachable || out.Stopped {
			t.Fatalf("round %d's second ask answered %+v, want refused", round, out)
		}
	}

	p.syncErr = nil

	if out := ask(); !out.Stopped || out.HomeKept != "" || !out.HomeSettled {
		t.Fatalf("once the home was written back the removal answered %+v, want stopped", out)
	}
}

// A WAIT IS ONE REMOVAL'S: bounded from its first ask, another compute's its own, and one not asked
// again for a while another removal's.
func TestAHomesWaitIsBoundedFromItsFirstAsk(t *testing.T) {
	t.Parallel()

	var w homeWaits

	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

	for _, step := range []struct {
		compute string
		after   time.Duration
		past    bool
	}{
		{"a", 0, false},
		{"a", homeWaitsFor - time.Second, false},
		{"b", homeWaitsFor, false},
		{"a", homeWaitsFor, true},
		{"a", homeWaitsFor + time.Second, false},
		{"b", 2*homeWaitForgets + homeWaitsFor, false},
	} {
		if got := w.past(step.compute, now.Add(step.after)); got != step.past {
			t.Fatalf("%s asked at +%s: past %t, want %t", step.compute, step.after, got, step.past)
		}
	}
}
