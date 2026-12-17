package node

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/guesthold"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
)

// A BROWSER GOLDEN'S BUILD IS LAUNCHED SAYING SO (#1109), and a build that is none is not: its
// backend checks Chrome's directory at its hold only for the one the command names.
func TestABrowserGoldensBuildIsLaunchedSayingSo(t *testing.T) {
	t.Parallel()

	for name, browser := range map[string]bool{"a browser golden's": true, "another's": false} {
		cmd := aBuild()
		cmd.BrowserGolden = browser

		r, host := launchingRunner(t, nil)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, cmd, false)
		if !res.OK || len(host.fakeProvider.launched) != 1 {
			t.Fatalf("%s: the build answered %+v (%s), %d launches", name, res.Workspace, res.Error,
				len(host.fakeProvider.launched))
		}

		if got := host.fakeProvider.launched[0].GoldenBrowser; got != browser {
			t.Errorf("%s: the build was launched saying it builds a browser golden %v, want %v", name, got, browser)
		}
	}
}

// chromeHost is a capturing host whose captures say what their builder said of Chrome.
type chromeHost struct {
	*capturingHost

	chrome string
}

func (h *chromeHost) Capture(ctx context.Context, id, snapshot, scope string) (provider.SnapshotEvidence, error) {
	ev, err := h.capturingHost.Capture(ctx, id, snapshot, scope)
	ev.Chrome = h.chrome

	return ev, err
}

// WHAT A BROWSER GOLDEN'S BUILDER SAID OF CHROME REACHES THE CAPTURE'S ANSWER (#1109), as its backend
// judged it, and only beside the evidence it was judged with; a guest unfit for Chrome's directory is
// answered unfit for chrome.
func TestACapturesAnswerSaysWhatItsBuilderSaidOfChrome(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.WorkspaceCommand{Compute: strings.Repeat("b", workspace.IDLength), Provider: config.ProviderFirecracker,
		Snapshot: "gold-1", Scope: "acme/web"}

	for name, c := range map[string]struct {
		chrome, want, unfit string
		err                 error
	}{
		"verified":   {chrome: provider.ChromeVerified, want: provider.ChromeVerified},
		"unverified": {chrome: provider.ChromeUnverified, want: provider.ChromeUnverified},
		"unfit": {chrome: provider.ChromeVerified, err: fmt.Errorf("firecracker: the guest never reached its hold: %w",
			guesthold.AwaitHeld(strings.NewReader(guesthold.Unfit+" "+guesthold.RefusedChrome+"\n"))),
			unfit: nodeapi.UnfitChrome},
	} {
		host := &chromeHost{capturingHost: &capturingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{
			kind: config.ProviderFirecracker, live: map[string]*provider.Instance{}}}, err: c.err}, chrome: c.chrome}
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenCapture, cmd, false)
		if res.Workspace == nil {
			t.Fatalf("%s: a capture answered nothing (%s)", name, res.Error)
		}

		if res.Workspace.GoldenChrome != c.want || res.Workspace.CaptureUnfit != c.unfit {
			t.Errorf("%s: a capture answered chrome %q and unfit %q, want %q and %q", name,
				res.Workspace.GoldenChrome, res.Workspace.CaptureUnfit, c.want, c.unfit)
		}
	}
}
