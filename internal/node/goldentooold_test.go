package node

import (
	"errors"
	"fmt"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

// A START ITS PROVIDER REFUSED FOR A GOLDEN TOO OLD FOR ITS TASK SAYS SO (#1321), so the plane says
// to build the golden again, and answers that nothing started even where its checkout was attached:
// the fork was refused while held, before its guest mounted it, so it holds nothing of its owner's
// and is discarded rather than kept for a recovery. A start refused for anything else says neither,
// its attached checkout kept as before.
func TestAStartRefusedForAGoldenTooOldSaysSo(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		err     error
		tooOld  bool
		nothing bool
	}{
		"its golden too old": {fmt.Errorf("firecracker: billet-x: %w: build it again", provider.ErrGoldenTooOld),
			true, true},
		"anything else": {errors.New("the restore was refused"), false, false},
	} {
		r, host := homesRunner(t, nil, nil)
		host.launchErr = c.err
		host.held = true

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, aLaunch(), false)
		if res.OK || res.Workspace == nil || res.Workspace.GoldenTooOld != c.tooOld ||
			res.Workspace.NothingStarted != c.nothing || res.Workspace.Stopped == c.nothing {
			t.Errorf("%s: a refused start whose checkout was attached answered %+v (%s), want golden too old %t "+
				"and nothing started %t", name, res.Workspace, res.Error, c.tooOld, c.nothing)
		}
	}
}
