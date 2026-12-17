package node

import (
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// aHomeToEmpty is the plane's emptying of an owner's EFS home.
func aHomeToEmpty() *nodeapi.HomeEmpty {
	return &nodeapi.HomeEmpty{EFS: anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE01").Home.EFS,
		NotAfter: time.Now().Add(time.Minute)}
}

// A NODE EMPTIES AN OWNER'S HOME AS THE PLANE ASKS IT, under the command's own credential, and
// answers what became of it (#1465): its attacher's outcome and count, and no workspace touched.
func TestANodeEmptiesAnOwnersEFSHome(t *testing.T) {
	t.Parallel()

	homes := &efsTestHomes{emptyAnswer: nodeapi.HomeEmptiedAnswer{Outcome: nodeapi.HomeEmptyPartial, Removed: 12}}
	r, host := efsRunner(t, homes)

	cmd := aHomeToEmpty()

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandHomeEmpty, nodeapi.WorkspaceCommand{HomeEmpty: cmd}, false)
	if !res.OK || res.Workspace.HomeEmptied == nil ||
		*res.Workspace.HomeEmptied != (nodeapi.HomeEmptiedAnswer{Outcome: nodeapi.HomeEmptyPartial, Removed: 12}) {
		t.Fatalf("the emptying answered %+v (%s), want the attacher's partial, 12", res.Workspace, res.Error)
	}

	if len(homes.emptied) != 1 || homes.emptied[0].AccessKeyID != "ASIAEXAMPLEEXAMPLE01" ||
		homes.emptied[0].SessionToken.Reveal() != "tokenEXAMPLE" {
		t.Errorf("the attacher was asked %v, not the command's credential", homes.emptied)
	}

	if len(homes.emptyBy) != 1 || !homes.emptyBy[0].Equal(cmd.NotAfter) {
		t.Errorf("the attacher was asked to end by %v, not the command's window's end %v", homes.emptyBy, cmd.NotAfter)
	}

	if specs := host.specs(); len(specs) != 0 || len(homes.attached) != 0 {
		t.Errorf("an emptying started %d specs and attached %d homes", len(specs), len(homes.attached))
	}
}

// AN EMPTYING THE NODE CANNOT CARRY OUT AS ASKED IS REFUSED (#1465): none named, one not whole, a
// node that attaches no EFS home, and an attacher's answer outside the closed set.
func TestAnEmptyingTheNodeCannotCarryOutIsRefused(t *testing.T) {
	t.Parallel()

	noCredential := aHomeToEmpty()
	noCredential.EFS.SessionToken = nil

	noWindow := aHomeToEmpty()
	noWindow.NotAfter = time.Time{}

	pastWindow := aHomeToEmpty()
	pastWindow.NotAfter = time.Now().Add(-time.Second)

	for name, c := range map[string]struct {
		cmd    nodeapi.WorkspaceCommand
		homes  HomeAttacher
		answer nodeapi.HomeEmptiedAnswer
		says   string
	}{
		"no home":           {nodeapi.WorkspaceCommand{}, &efsTestHomes{}, nodeapi.HomeEmptiedAnswer{}, "names no home"},
		"no credential":     {nodeapi.WorkspaceCommand{HomeEmpty: noCredential}, &efsTestHomes{}, nodeapi.HomeEmptiedAnswer{}, "refused"},
		"no window":         {nodeapi.WorkspaceCommand{HomeEmpty: noWindow}, &efsTestHomes{}, nodeapi.HomeEmptiedAnswer{}, "does not say when"},
		"past its window":   {nodeapi.WorkspaceCommand{HomeEmpty: pastWindow}, &efsTestHomes{}, nodeapi.HomeEmptiedAnswer{}, "window ended"},
		"no EFS attacher":   {nodeapi.WorkspaceCommand{HomeEmpty: aHomeToEmpty()}, &recordingHomes{where: efsWhere}, nodeapi.HomeEmptiedAnswer{}, "provisions no home"},
		"an undefined word": {nodeapi.WorkspaceCommand{HomeEmpty: aHomeToEmpty()}, &efsTestHomes{}, nodeapi.HomeEmptiedAnswer{Outcome: "gone"}, "does not define"},
		"a count below none": {nodeapi.WorkspaceCommand{HomeEmpty: aHomeToEmpty()}, &efsTestHomes{},
			nodeapi.HomeEmptiedAnswer{Outcome: nodeapi.HomeEmptyDone, Removed: -1}, "below none"},
	} {
		if e, ok := c.homes.(*efsTestHomes); ok {
			e.emptyAnswer = c.answer
		}

		r, _ := efsRunner(t, c.homes)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandHomeEmpty, c.cmd, false)
		if res.OK || !strings.Contains(res.Error, c.says) {
			t.Errorf("%s: the emptying answered %+v (%s), want it refused saying %q", name, res.Workspace, res.Error,
				c.says)
		}
	}
}
