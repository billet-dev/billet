package node

import (
	"errors"
	"strings"
	"testing"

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

			if len(engine.passkeysOf) != 1 || engine.passkeysOf[0] != res.Workspace.Browser.Launch {
				t.Errorf("the engine was asked of launches %v, want the one started", engine.passkeysOf)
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

			if len(engine.passkeysOf) != 1 || len(engine.started) != 1 {
				t.Errorf("the engine was asked %d times and started %d", len(engine.passkeysOf), len(engine.started))
			}
		})
	}
}

// A START NOT ASKED ASKS ITS ENGINE NOTHING.
func TestAStartNotAskedOfItsPasskeysAsksNothing(t *testing.T) {
	t.Parallel()

	engine := &fakeEngine{passkeys: guestbrowser.PasskeysNotRefused}

	res := browsingRunner(t, newBrowsingHost(t, engine)).WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch,
		aBrowserLaunch(t), false)
	if !res.OK || res.Workspace.Browser.Passkeys != "" || len(engine.passkeysOf) != 0 {
		t.Errorf("a start not asked answered %+v (%s) after asking %v", res.Workspace, res.Error, engine.passkeysOf)
	}
}
