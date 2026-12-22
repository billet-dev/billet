package node

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// A BUILD ASKED AGAIN IS ANSWERED STARTED ONLY ON ITS BACKEND'S OBSERVATION (#1403): an instance
// running as the backend's could-not-tell (a Firecracker builder whose socket is gone beside a cgroup
// it cannot read) may be one that never started, so it is answered neither started nor absent, and
// nothing is launched over it.
func TestABuildAskedAgainIsStartedOnlyOnItsBackendsObservation(t *testing.T) {
	t.Parallel()

	for name, observed := range map[string]bool{"observed running": true, "running as could-not-tell": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cmd := aBuild()

			instance, err := instanceOf(cmd.Compute)
			if err != nil {
				t.Fatal(err)
			}

			r, host := launchingRunner(t, map[string]*provider.Instance{
				instance: {ID: instance, Name: instance, Running: true, RunningObserved: observed},
			})

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, cmd, false)

			if launched := len(host.fakeProvider.launched); launched != 0 {
				t.Fatalf("a build asked again over its instance launched %d more", launched)
			}

			switch {
			case observed && !res.OK:
				t.Fatalf("a build asked again over one observed running = %+v (%s), want it answered started",
					res.Workspace, res.Error)
			case !observed && (res.OK || res.Workspace == nil || res.Workspace.NothingStarted ||
				!strings.Contains(res.Error, "cannot be told")):
				t.Fatalf("a build asked again over one running as could-not-tell = %+v (%s), want could-not-tell, "+
					"never nothing started", res.Workspace, res.Error)
			}
		})
	}
}
