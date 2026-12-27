package nodeclient

import (
	"fmt"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// A START ASKED OF ITS PASSKEYS IS CARRIED OUT ONLY ON THE WIRE THAT CARRIES THE ANSWER (#2452), and one
// that asks nothing is not held to it.
func TestAPasskeysQuestionIsTakenOnlyOnItsWire(t *testing.T) {
	t.Parallel()

	start := func(passkeys bool) nodeapi.Command {
		return nodeapi.Command{ID: "p1", Kind: nodeapi.CommandBrowserLaunch, Workspace: &nodeapi.WorkspaceCommand{
			Compute: strings.Repeat("a", 32),
			Browser: &nodeapi.BrowserStart{Session: strings.Repeat("b", 32), Passkeys: passkeys}}}
	}

	older := &workspaceCompute{}
	if res := execute(t.Context(), older, start(true), false, nodeapi.VersionBrowserPasskeys-1); res.OK ||
		!strings.Contains(res.Error, fmt.Sprintf("needs protocol %d", nodeapi.VersionBrowserPasskeys)) ||
		len(older.asked) != 0 {
		t.Errorf("below its wire the question answered %+v after asking the runtime %v", res, older.asked)
	}

	for wire, asks := range map[int]bool{nodeapi.VersionBrowserPasskeys: true, nodeapi.VersionBrowserPasskeys - 1: false} {
		c := &workspaceCompute{}
		if res := execute(t.Context(), c, start(asks), false, wire); !res.OK || len(c.asked) != 1 {
			t.Errorf("at wire %d a start asking %t answered %+v after asking the runtime %v", wire, asks, res, c.asked)
		}
	}
}
