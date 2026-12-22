package nodeclient

import (
	"fmt"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// A HOME'S EMPTYING IS TAKEN ONLY ON THE WIRE THAT CARRIES IT (#1465): from a pairing that
// negotiated below VersionHomeEmpty it is refused by name and never reaches the runtime, and at
// it, it does.
func TestAHomesEmptyingIsTakenOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "e1", Kind: nodeapi.CommandHomeEmpty,
		Workspace: &nodeapi.WorkspaceCommand{HomeEmpty: &nodeapi.HomeEmpty{}}}

	older := &workspaceCompute{}
	if res := execute(t.Context(), older, cmd, false, nodeapi.VersionHomeEmpty-1); res.OK ||
		!strings.Contains(res.Error, fmt.Sprintf("needs protocol %d", nodeapi.VersionHomeEmpty)) ||
		len(older.asked) != 0 {
		t.Errorf("an emptying on wire %d answered %+v after asking the runtime %v", nodeapi.VersionHomeEmpty-1, res,
			older.asked)
	}

	current := &workspaceCompute{}
	if res := execute(t.Context(), current, cmd, false, nodeapi.VersionHomeEmpty); !res.OK ||
		len(current.asked) != 1 {
		t.Errorf("an emptying on wire %d answered %+v after asking the runtime %v", nodeapi.VersionHomeEmpty, res,
			current.asked)
	}
}
