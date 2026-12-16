package nodeclient

import (
	"context"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// chromeCompute answers every workspace command with what a browser golden's builder said of Chrome,
// and a Chrome refusal on its capture and its hold.
type chromeCompute struct{ workspaceCompute }

func (chromeCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{Error: "unfit", Workspace: &nodeapi.WorkspaceResult{
		GoldenChrome: nodeapi.ChromeVerified, CaptureUnfit: nodeapi.UnfitChrome,
		Hold: &nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitChrome},
	}}
}

// WHAT A BROWSER GOLDEN'S BUILDER SAID OF CHROME IS SAID ONLY ON THE WIRE THAT CARRIES IT (#1109): a
// plane below it would refuse the whole answer, so the word is left out there, and its Chrome refusal
// is said as the guest's, a word that plane knows, wherever it travels.
func TestWhatABuilderSaidOfChromeIsSaidOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "l1", Kind: nodeapi.CommandGoldenCapture,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	below := execute(t.Context(), &chromeCompute{}, cmd, false, nodeapi.VersionChromeCheck-1)
	if w := below.Workspace; w == nil || w.GoldenChrome != "" || w.CaptureUnfit != nodeapi.UnfitGuest ||
		w.Hold == nil || w.Hold.Reason != nodeapi.UnfitGuest || below.Error == "" {
		t.Errorf("below the chrome-check wire answered %+v (%s), want the word left out and chrome said as guest",
			below.Workspace, below.Error)
	}

	at := execute(t.Context(), &chromeCompute{}, cmd, false, nodeapi.VersionChromeCheck)
	if w := at.Workspace; w == nil || w.GoldenChrome != nodeapi.ChromeVerified || w.CaptureUnfit != nodeapi.UnfitChrome ||
		w.Hold == nil || w.Hold.Reason != nodeapi.UnfitChrome {
		t.Errorf("at the chrome-check wire answered %+v (%s), want it said", at.Workspace, at.Error)
	}
}
