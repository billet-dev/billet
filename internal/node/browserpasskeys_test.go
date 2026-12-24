package node

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// A START ASKED OF ITS PASSKEYS ANSWERS ITS ENGINE'S WORD (#2452): what it found; an engine too old to be
// asked, but for a listed launch, whose policy may be what an older engine refuses for; and nothing for
// could-not-tell. None of them fails the start.
func TestAStartAskedOfItsPasskeysSaysWhatItsEngineFound(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		answer guestbrowser.PasskeyAnswer
		err    error
		listed bool
		want   string
	}{
		"refused":             {guestbrowser.PasskeysRefused, nil, false, nodeapi.BrowserPasskeysRefused},
		"not refused":         {guestbrowser.PasskeysNotRefused, nil, false, nodeapi.BrowserPasskeysNotRefused},
		"listed, not refused": {guestbrowser.PasskeysNotRefused, nil, true, nodeapi.BrowserPasskeysNotRefused},
		"too old":             {"", guestbrowser.ErrRequestInvalid, false, nodeapi.BrowserPasskeysEngineTooOld},
		"listed, too old":     {"", guestbrowser.ErrRequestInvalid, true, ""},
		"could not tell":      {"", errors.New("the page did not load"), false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			engine := &fakeEngine{passkeys: c.answer, passkeysErr: c.err}
			host := newBrowsingHost(t, engine)
			r := browsingRunner(t, host)

			launch := aBrowserLaunch(t)
			launch.Browser.Passkeys = true

			if c.listed {
				launch.Network = &nodeapi.WorkspaceNetwork{Hosts: []string{"www.example.com"},
					Deny: []string{"198.51.100.0/24"}}
			}

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false)
			if !res.OK || res.Workspace.Browser == nil || res.Workspace.Browser.Passkeys != c.want {
				t.Fatalf("the start answered %+v (%s), want it started saying %q", res.Workspace, res.Error, c.want)
			}

			// "NOT REFUSED" IS ASKED TWICE before it is believed.
			asks := 1
			if c.answer == guestbrowser.PasskeysNotRefused {
				asks = 2
			}

			if len(engine.passkeysOf) != asks || engine.passkeysOf[0] != res.Workspace.Browser.Launch {
				t.Errorf("the engine was asked of launches %v, want the one started %d times", engine.passkeysOf, asks)
			}

			// THE LAUNCH'S LIST IS SAID TO THE ENGINE, and only for one that has it.
			host.mu.Lock()
			said := strings.Contains(string(host.wrote), `"listed":true`)
			host.mu.Unlock()

			if said != c.listed {
				t.Errorf("the engine was told its launch is listed: %t, want %t", said, c.listed)
			}

			// A START ASKED AGAIN ANSWERS WHAT THE FIRST FOUND and asks its engine nothing more; one
			// whose plane does not ask is told nothing.
			again := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false)
			if !again.OK || again.Workspace.Browser.Passkeys != c.want {
				t.Errorf("the start asked again answered %+v (%s)", again.Workspace, again.Error)
			}

			plain := *launch.Browser
			plain.Passkeys = false
			launch.Browser = &plain

			if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false); !res.OK ||
				res.Workspace.Browser.Passkeys != "" {
				t.Errorf("a start not asking was told %+v (%s)", res.Workspace, res.Error)
			}

			if len(engine.passkeysOf) != asks || len(engine.started) != 1 {
				t.Errorf("the engine was asked %d times and started %d", len(engine.passkeysOf), len(engine.started))
			}
		})
	}
}

// A START NOT ASKED ASKS ITS ENGINE NOTHING, and asked again with the question (a plane upgraded since,
// say) it is asked then, once, of the launch that runs.
func TestAStartIsAskedOfItsPasskeysOnceItsPlaneAsks(t *testing.T) {
	t.Parallel()

	engine := &fakeEngine{passkeys: guestbrowser.PasskeysRefused}
	r := browsingRunner(t, newBrowsingHost(t, engine))
	launch := aBrowserLaunch(t)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false)
	if !res.OK || res.Workspace.Browser.Passkeys != "" || len(engine.passkeysOf) != 0 {
		t.Fatalf("a start not asked answered %+v (%s) after asking %v", res.Workspace, res.Error, engine.passkeysOf)
	}

	launch.Browser.Passkeys = true

	for range 2 {
		again := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false)
		if !again.OK || again.Workspace.Browser.Passkeys != nodeapi.BrowserPasskeysRefused {
			t.Errorf("the start asked again with the question answered %+v (%s)", again.Workspace, again.Error)
		}
	}

	if len(engine.passkeysOf) != 1 || engine.passkeysOf[0] != res.Workspace.Browser.Launch || len(engine.started) != 1 {
		t.Errorf("the engine was asked of %v and started %d times, want its one launch asked once", engine.passkeysOf,
			len(engine.started))
	}
}

// A STALLED GUEST IS NOT A CHROME THAT TAKES PASSKEYS: "not refused" said once and not again is what
// the second answer says, since the golden keeps it for good.
func TestNotRefusedSaidOnceIsNotBelieved(t *testing.T) {
	t.Parallel()

	engine := &fakeEngine{passkeys: guestbrowser.PasskeysNotRefused, passkeysThen: guestbrowser.PasskeysRefused}
	launch := aBrowserLaunch(t)
	launch.Browser.Passkeys = true

	began := time.Now()

	res := browsingRunner(t, newBrowsingHost(t, engine)).WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch,
		launch, false)
	if !res.OK || res.Workspace.Browser.Passkeys != nodeapi.BrowserPasskeysRefused || len(engine.passkeysOf) != 2 {
		t.Errorf("the start answered %+v (%s) after %d asks, want refused after 2", res.Workspace, res.Error,
			len(engine.passkeysOf))
	}

	if took := time.Since(began); took < passkeysPause {
		t.Errorf("the two asks were %s apart at most, want at least %s", took, passkeysPause)
	}
}

// AN ANSWER IS REPEATED ONLY WITHIN ITS ROUND: a start asked again since an operator had its golden asked again
// asks its engine afresh, and answers that.
func TestAStartAskedInAnotherRoundAsksItsEngineAgain(t *testing.T) {
	t.Parallel()

	engine := &fakeEngine{passkeysErr: errors.New("the page did not load")}
	r := browsingRunner(t, newBrowsingHost(t, engine))
	launch := aBrowserLaunch(t)
	launch.Browser.Passkeys = true

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false)
	if !res.OK || res.Workspace.Browser.Passkeys != "" {
		t.Fatalf("the start answered %+v (%s), want could-not-tell", res.Workspace, res.Error)
	}

	engine.passkeys, engine.passkeysErr = guestbrowser.PasskeysRefused, nil

	next := *launch.Browser
	next.PasskeysRound = 1
	launch.Browser = &next

	for range 2 {
		again := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false)
		if !again.OK || again.Workspace.Browser.Passkeys != nodeapi.BrowserPasskeysRefused {
			t.Errorf("asked in the next round it answered %+v (%s), want refused", again.Workspace, again.Error)
		}
	}

	if len(engine.passkeysOf) != 2 || len(engine.started) != 1 {
		t.Errorf("the engine was asked %d times and started %d, want once a round of its one launch",
			len(engine.passkeysOf), len(engine.started))
	}
}
