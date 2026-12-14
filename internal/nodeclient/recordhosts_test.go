package nodeclient

import (
	"fmt"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// A RECORDING START, AND THE READ OF ITS RECORD, GO ONLY ON THE WIRE THAT CARRIES THEM (#1587):
// from a pairing below VersionBrowserRecordHosts each is refused by name and never reaches the
// runtime, and at it, each does; a start that records nothing is not held to it.
func TestARecordingGoesOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	compute, session := strings.Repeat("a", 32), strings.Repeat("b", 32)
	recording := nodeapi.Command{ID: "r1", Kind: nodeapi.CommandBrowserLaunch, Workspace: &nodeapi.WorkspaceCommand{
		Compute: compute, Browser: &nodeapi.BrowserStart{Session: session, RecordHosts: true}}}
	read := nodeapi.Command{ID: "h1", Kind: nodeapi.CommandBrowserHosts, Workspace: &nodeapi.WorkspaceCommand{
		Compute: compute, Browser: &nodeapi.BrowserStart{Session: session, Launch: "launch-1"}}}

	for _, cmd := range []nodeapi.Command{recording, read} {
		older := &workspaceCompute{}
		if res := execute(t.Context(), older, cmd, false, nodeapi.VersionBrowserRecordHosts-1); res.OK ||
			!strings.Contains(res.Error, fmt.Sprintf("needs protocol %d", nodeapi.VersionBrowserRecordHosts)) ||
			len(older.asked) != 0 {
			t.Errorf("on wire %d a %s answered %+v after asking the runtime %v", nodeapi.VersionBrowserRecordHosts-1,
				cmd.Kind, res, older.asked)
		}

		current := &workspaceCompute{}
		if res := execute(t.Context(), current, cmd, false, nodeapi.VersionBrowserRecordHosts); !res.OK ||
			len(current.asked) != 1 {
			t.Errorf("on wire %d a %s answered %+v after asking the runtime %v", nodeapi.VersionBrowserRecordHosts,
				cmd.Kind, res, current.asked)
		}
	}

	plain := recording
	plain.Workspace = &nodeapi.WorkspaceCommand{Compute: compute, Browser: &nodeapi.BrowserStart{Session: session}}

	older := &workspaceCompute{}
	if res := execute(t.Context(), older, plain, false, nodeapi.VersionBrowserRecordHosts-1); !res.OK ||
		len(older.asked) != 1 {
		t.Errorf("on wire %d a start recording nothing answered %+v after asking the runtime %v",
			nodeapi.VersionBrowserRecordHosts-1, res, older.asked)
	}
}
