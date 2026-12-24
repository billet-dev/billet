package node

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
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
	// left is what an earlier removal left: a VMM proved stopped, or one that cannot be read.
	left    bool
	leftErr error
	// goneAtFinish removes the instance before its finish answers, whatever that answers.
	goneAtFinish bool
	// lapses is a settle that lapses before the VMM can be paused, where a bound was given.
	lapses bool
}

func (p *homeKeepingProvider) FinishSaved(ctx context.Context, instance string) error {
	err := p.settlingProvider.FinishSaved(ctx, instance)

	if p.goneAtFinish {
		p.mu.Lock()
		delete(p.live, instance)
		p.mu.Unlock()
	}

	return err
}

func (p *homeKeepingProvider) DestroySaved(ctx context.Context, instance string, by time.Time,
) (provider.Teardown, error) {
	if p.lapses && !by.IsZero() {
		p.note("lapsed")

		return provider.TeardownRequested, provider.ErrSettleLapsed
	}

	return p.settlingProvider.DestroySaved(ctx, instance, by)
}

func (p *homeKeepingProvider) SettleSaved(context.Context, string) (bool, error) {
	p.note("settle-earlier")

	return p.left, p.leftErr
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
		syncErr, settleErr, startErr   error
		home                           string
		notAsked, noHome, owed, lapses bool
		// waits is a removal that has not waited as long as it may.
		waits              bool
		acts, kept, reason string
		stopped            bool
		restarted, left    bool
	}{
		"written back": {acts: "sync,settle,destroy-saved", stopped: true},
		"waiting": {syncErr: unsettled(provider.UnsettledSync), waits: true, home: notAnswering,
			acts: "sync"},
		"its storage not answering": {startErr: unsettled(provider.UnsettledNoAgent), syncErr: unsettled(provider.UnsettledSync), home: notAnswering,
			acts: "sync,resume-agent", kept: nodeapi.HomeKeptUnreachable},
		"too slow, its storage answering": {startErr: unsettled(provider.UnsettledNoAgent), syncErr: unsettled(provider.UnsettledSync),
			home: `{"state":"answering"}` + "\n", acts: "sync,resume-agent", kept: nodeapi.HomeKeptUnsettled},
		"a guest that says nothing of its storage": {startErr: unsettled(provider.UnsettledNoAgent), syncErr: unsettled(provider.UnsettledSync), acts: "sync,resume-agent",
			kept: nodeapi.HomeKeptUnsettled},
		"a guest that did not answer the sync, nor its agent's start": {syncErr: errors.New("timed out"),
			startErr: errors.New("timed out"), acts: "sync,resume-agent", kept: nodeapi.HomeKeptUnsettled, left: true},
		"an agent an earlier ask ended": {syncErr: unsettled(provider.UnsettledSync), acts: "sync,resume-agent",
			kept: nodeapi.HomeKeptUnsettled, restarted: true},
		"an agent an earlier ask ended, which did not start again": {syncErr: unsettled(provider.UnsettledSync),
			startErr: errors.New("failed"), acts: "sync,resume-agent", kept: nodeapi.HomeKeptUnsettled, left: true},
		"a home only the ledger names": {noHome: true, owed: true, syncErr: unsettled(provider.UnsettledSync),
			waits: true, acts: "sync"},
		"lost as its agent ended": {settleErr: unsettled(provider.UnsettledSync), home: notAnswering,
			acts: "sync,settle,resume-agent", kept: nodeapi.HomeKeptUnreachable, restarted: true},
		"lost as its agent ended, which did not start again": {settleErr: unsettled(provider.UnsettledSync),
			startErr: errors.New("failed"), acts: "sync,settle,resume-agent", kept: nodeapi.HomeKeptUnsettled,
			left: true},
		"an agent that did not end, which writes on": {settleErr: unsettled(provider.UnsettledAgent),
			acts: "sync,settle,resume-agent", kept: nodeapi.HomeKeptUnsettled, restarted: true},
		"a settle that lapsed before the stop": {lapses: true, acts: "sync,settle,lapsed,resume-agent",
			kept: nodeapi.HomeKeptUnsettled, restarted: true},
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
			p := &homeKeepingProvider{syncErr: tc.syncErr, home: tc.home, lapses: tc.lapses, settlingProvider: &settlingProvider{
				checkoutProvider: &checkoutProvider{fakeProvider: fake}, settleErr: tc.settleErr, startErr: tc.startErr}}
			r := settlingRunner(t, p.settlingProvider, compute)
			r.provider = p

			// AN EARLIER ASK, since the first always waits.
			r.homeAsks.again(compute)

			cmd := nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderDocker}
			if !tc.notAsked {
				cmd.KeepHome = &nodeapi.KeepHome{Owed: tc.owed, Last: !tc.waits}
			}

			if !tc.noHome {
				cmd.Home = aNamedHome()
			}

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroySaved, cmd, false)
			if !res.OK {
				t.Fatalf("answered %s", res.Error)
			}

			if got := strings.TrimPrefix(p.done(), "settle-earlier,"); got != tc.acts {
				t.Fatalf("asked the backend %q, want %q", got, tc.acts)
			}

			out := res.Workspace
			if out.HomeKept != tc.kept || out.HomeWaiting != tc.waits || out.Stopped != tc.stopped || out.HomeUnsettled != tc.reason ||
				out.AgentRestarted != tc.restarted || out.AgentNotRestarted != tc.left || out.CheckoutUnread ||
				out.CheckoutUnsaved {
				t.Fatalf("answered %+v, want kept %q stopped %t unsettled %q restarted %t left stopped %t", out,
					tc.kept, tc.stopped, tc.reason, tc.restarted, tc.left)
			}
		})
	}
}

// A REMOVAL REFUSED FOR ITS HOME IS NO DEAD END (#1182): each is asked twice though it says it is
// its last, as one first asked after a restart or a long absence is, and once the
// home is written back it is carried out.
func TestARemovalRefusedForItsHomeWorksWhenAskedAgain(t *testing.T) {
	t.Parallel()

	fake, compute := aWorkspaceVMM()
	p := &homeKeepingProvider{syncErr: &provider.HomeUnsettled{Why: provider.UnsettledSync}, home: notAnswering,
		settlingProvider: &settlingProvider{checkoutProvider: &checkoutProvider{fakeProvider: fake}}}
	r := settlingRunner(t, p.settlingProvider, compute)
	r.provider = p

	ask := func() *nodeapi.WorkspaceResult {
		t.Helper()

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroySaved, nodeapi.WorkspaceCommand{
			Compute: compute, Provider: config.ProviderDocker, Home: aNamedHome(), KeepHome: &nodeapi.KeepHome{Last: true}}, false)
		if !res.OK {
			t.Fatalf("answered %s", res.Error)
		}

		return res.Workspace
	}

	for round := range 2 {
		if out := ask(); out.HomeKept != "" || out.Stopped || !out.HomeWaiting {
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

// WHAT AN EARLIER REMOVAL LEFT IS SETTLED BEFORE THE GUEST IS ASKED ANYTHING (#1182): a VMM it proved
// stopped is finished without its home, and one that cannot be told is asked nothing.
func TestAnEarlierRemovalIsSettledBeforeItsHomeIsAsked(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		left    bool
		leftErr error
		acts    string
		ok      bool
	}{
		"nothing left":   {acts: "settle-earlier,sync,settle,destroy-saved", ok: true},
		"proved stopped": {left: true, acts: "settle-earlier", ok: true},
		"could not tell": {leftErr: errors.New("the VMM did not say"), acts: "settle-earlier"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake, compute := aWorkspaceVMM()
			// A GUEST THAT ANSWERS NOTHING, which refuses only a removal with a guest to ask.
			p := &homeKeepingProvider{left: tc.left, leftErr: tc.leftErr, settlingProvider: &settlingProvider{
				checkoutProvider: &checkoutProvider{fakeProvider: fake}}}

			if tc.left {
				p.syncErr, p.settleErr = errors.New("no guest"), errors.New("no guest")
			}

			r := settlingRunner(t, p.settlingProvider, compute)
			r.provider = p

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroySaved, nodeapi.WorkspaceCommand{
				Compute: compute, Provider: config.ProviderDocker, Home: aNamedHome(), KeepHome: &nodeapi.KeepHome{}}, false)
			if got := p.done(); res.OK != tc.ok || tc.ok && !res.Workspace.Stopped || got != tc.acts {
				t.Fatalf("answered %t %q after %q, want ok %t after %q", res.OK, res.Error, got, tc.ok, tc.acts)
			}

			// AND ITS HOME LET GO OF, before it is answered stopped.
			homes, ok := r.homes[config.HomesCephFS].(*recordingHomes)
			if !ok {
				t.Fatal("the runner's homes are not the recorder")
			}

			if tc.ok && !slices.Equal(homes.detached, []string{compute + "/cephfs"}) {
				t.Fatalf("let go of the homes of %v, want only %s's", homes.detached, compute)
			}

			// FINISHED, NEVER STOPPED AFRESH, only where it was proved stopped.
			if finished := len(p.finished) == 1; finished != tc.left {
				t.Fatalf("its earlier stop was finished %t, want %t", finished, tc.left)
			}
		})
	}
}

// A FINISH THAT FAILS AFTER ITS VMM WENT IS STILL A STOP (#1182): asked again with no instance to find,
// the removal is finished rather than refused as a checkout nobody can ask.
func TestAFailedFinishOfAProvedStopIsFinishedWhenAskedAgain(t *testing.T) {
	t.Parallel()

	for name, gone := range map[string]bool{"its instance gone": true, "its instance found still": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			aFailedFinishIsFinishedAgain(t, gone)
		})
	}
}

func aFailedFinishIsFinishedAgain(t *testing.T, gone bool) {
	t.Helper()

	fake, compute := aWorkspaceVMM()
	p := &homeKeepingProvider{left: true, goneAtFinish: gone, settlingProvider: &settlingProvider{
		checkoutProvider: &checkoutProvider{fakeProvider: fake, finishFails: 1}}}
	r := settlingRunner(t, p.settlingProvider, compute)
	r.provider = p

	ask := func() nodeapi.CommandResult {
		return r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroySaved, nodeapi.WorkspaceCommand{
			Compute: compute, Provider: config.ProviderDocker, Home: aNamedHome(), KeepHome: &nodeapi.KeepHome{}}, false)
	}

	if res := ask(); res.OK {
		t.Fatalf("a finish that failed answered %+v", res.Workspace)
	}

	homes, ok := r.homes[config.HomesCephFS].(*recordingHomes)
	if !ok {
		t.Fatal("the runner's homes are not the recorder")
	}

	if len(homes.detached) != 0 {
		t.Fatalf("a finish that failed let go of the homes of %v", homes.detached)
	}

	// THE PROOF GONE WITH WHAT WAS REMOVED: only what this process remembers says it stopped.
	p.left = false

	if res := ask(); !res.OK || !res.Workspace.Stopped || res.Workspace.CheckoutUnread {
		t.Fatalf("asked again it answered %t %q %+v, want stopped", res.OK, res.Error, res.Workspace)
	}

	if len(p.finished) != 2 || strings.Contains(p.done(), "destroy") {
		t.Fatalf("it was finished %d times after %v, want twice and never stopped afresh", len(p.finished), p.done())
	}

	if len(homes.detached) != 1 {
		t.Fatalf("it let go of the homes of %v, want its own once", homes.detached)
	}
}
