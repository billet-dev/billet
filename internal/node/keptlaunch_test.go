package node

import (
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// A BUILD ASKED AGAIN OVER AN INSTANCE ITS LAUNCH LEFT NOT RUNNING FINISHES ITS TEARDOWN, AND ONLY ON ITS PROOF
// STARTS AGAIN (#2383): a launch that failed after its clone was asked keeps its jail while its store cannot
// discard, and every start asked again met it and stopped there, leaving the build launching for ever. Now the
// start asks the backend to destroy it: refused, or asked and not proved, it is could-not-tell as before, and
// nothing is launched; proved gone, the build is launched again, and a launch refused again with nothing left
// says nothing started, which is what lets the control plane fail the golden.
func TestABuildAskedAgainFinishesItsFailedLaunch(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		destroyErr error
		async      bool
		launchErr  error
		// launched is whether a launch is made; started whether the build is answered started.
		launched, started bool
		// nothingStarted is what a failed answer must say.
		nothingStarted bool
		clause         string
	}{
		{name: "its store still cannot discard", destroyErr: errors.New("the store is unreachable"),
			clause: "its teardown could not be finished"},
		{name: "its teardown is asked and not proved", async: true, clause: "asked but not proved"},
		{name: "its teardown is proved", launched: true, started: true},
		{name: "proved, and its launch refused again", launchErr: errors.New("its root is past its reservation"),
			launched: true, nothingStarted: true, clause: "its root is past its reservation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cmd := aBuild()

			instance, err := instanceOf(cmd.Compute)
			if err != nil {
				t.Fatal(err)
			}

			r, host := launchingRunner(t, map[string]*provider.Instance{
				instance: {ID: instance, Name: instance, Running: false},
			})
			host.fakeProvider.destroyErr = tc.destroyErr
			host.fakeProvider.asyncTeardown = tc.async
			host.fakeProvider.launchErr = tc.launchErr

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, cmd, false)

			if attempts := host.fakeProvider.destroyAttempts; len(attempts) != 1 || attempts[0] != instance {
				t.Errorf("the start asked the backend to destroy %v, want its instance once", attempts)
			}

			if launched := len(host.fakeProvider.launched) > 0; launched != tc.launched {
				t.Errorf("a launch was made %t, want %t", launched, tc.launched)
			}

			if tc.started {
				if !res.OK {
					t.Errorf("the build was answered %+v (%s), want it started", res.Workspace, res.Error)
				}

				return
			}

			if res.OK || res.Workspace == nil || res.Workspace.NothingStarted != tc.nothingStarted ||
				!strings.Contains(res.Error, tc.clause) {
				t.Errorf("the build was answered %+v (%s), want refused saying %q, nothing started %t",
					res.Workspace, res.Error, tc.clause, tc.nothingStarted)
			}
		})
	}
}

// A BUILD ASKED AGAIN OVER AN INSTANCE ITS BACKEND CANNOT SAY IS NOT RUNNING DESTROYS NOTHING (#2383): only the
// backend's word that it is not running lets a start finish a teardown.
func TestABuildAskedAgainDestroysNothingThatMayRun(t *testing.T) {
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

			r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, cmd, false)

			if attempts := host.fakeProvider.destroyAttempts; len(attempts) != 0 {
				t.Errorf("a start over an instance that may run destroyed %v", attempts)
			}
		})
	}
}
