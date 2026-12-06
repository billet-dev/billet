package node

import (
	"errors"
	"fmt"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

// A START ITS PROVIDER REFUSED FOR A GOLDEN TOO OLD FOR ITS TASK SAYS SO (#1321), so the plane says
// to build the golden again; a start refused for anything else never does.
func TestAStartRefusedForAGoldenTooOldSaysSo(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"its golden too old": {fmt.Errorf("firecracker: billet-x: %w: build it again", provider.ErrGoldenTooOld), true},
		"anything else":      {errors.New("the restore was refused"), false},
	} {
		r, host := homesRunner(t, nil, nil)
		host.launchErr = c.err

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, aLaunch(), false)
		if res.OK || res.Workspace == nil || res.Workspace.GoldenTooOld != c.want {
			t.Errorf("%s: a refused start answered %+v (%s), want golden too old %t", name, res.Workspace, res.Error,
				c.want)
		}
	}
}
