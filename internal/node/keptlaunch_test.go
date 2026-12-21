package node

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// A BUILD ASKED AGAIN OVER AN INSTANCE ITS LAUNCH LEFT NOT RUNNING ENDS WHAT THAT LAUNCH KEPT THROUGH ITS BACKEND,
// AND ONLY THEN STARTS AGAIN (#2383): a launch that failed after its clone was asked keeps its jail while its store
// cannot discard, and every start asked again met it and stopped there, leaving the build launching for ever. Now
// the start asks the backend to end it, which judges again under its own lock: refused, it is could-not-tell as
// before, and nothing is launched; ended, the build is launched again, after the end, and a launch refused again
// with nothing left says nothing started and why, which is what lets the control plane fail the golden.
func TestABuildAskedAgainEndsWhatItsFailedLaunchKept(t *testing.T) {
	t.Parallel()

	refusedRoot := &provider.RootRefused{Reason: provider.RootOverReservation, Bytes: 30 << 30,
		Generation: "ubuntu-2404-x64@g2"}

	for _, tc := range []struct {
		name      string
		endErr    error
		launchErr error
		// launched is whether a launch is made; started whether the build is answered started.
		launched, started bool
		// nothingStarted is what a failed answer must say.
		nothingStarted bool
		clause         string
	}{
		{name: "its backend refuses to end it", endErr: errors.New("a VMM of it may be there"),
			clause: "what its launch kept could not be ended"},
		{name: "its backend ends it", launched: true, started: true},
		{name: "ended, and its launch refused again", launchErr: refusedRoot, launched: true, nothingStarted: true,
			clause: "root is refused (root_over_reservation)"},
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
			host.endErr = tc.endErr
			host.fakeProvider.launchErr = tc.launchErr

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, cmd, false)

			want := []string{"end " + instance}
			if tc.launched {
				want = append(want, "launch "+instance)
			}

			if calls := host.callsMade(); !slices.Equal(calls, want) {
				t.Errorf("the start asked %v, want %v", calls, want)
			}

			if attempts := host.destroyAttempts; len(attempts) != 0 {
				t.Errorf("the start destroyed %v through a plain Destroy, want only the backend's end", attempts)
			}

			if tc.started {
				if !res.OK {
					t.Errorf("the build was answered %+v (%s), want it started", res.Workspace, res.Error)
				}

				return
			}

			if res.OK || res.Workspace == nil || res.Workspace.NothingStarted != tc.nothingStarted ||
				!strings.Contains(res.Error, tc.clause) {
				t.Fatalf("the build was answered %+v (%s), want refused saying %q, nothing started %t",
					res.Workspace, res.Error, tc.clause, tc.nothingStarted)
			}

			if tc.launchErr != nil && (res.Workspace.RootRefused != nodeapi.RootOverReservation ||
				res.Workspace.RootNeeded != refusedRoot.Bytes || res.Workspace.RootGeneration != refusedRoot.Generation) {
				t.Errorf("the refused launch says %+v, want its root refused past its reservation, needing 30 GiB of "+
					"its next generation", res.Workspace)
			}
		})
	}
}

// A BACKEND THAT CANNOT END WHAT A FAILED BUILD KEPT LEAVES IT COULD-NOT-TELL, AS BEFORE (#2383): nothing is
// destroyed or launched over an instance it found not running.
func TestABackendThatCannotEndAFailedBuildLeavesItCouldNotTell(t *testing.T) {
	t.Parallel()

	cmd := aBuild()

	instance, err := instanceOf(cmd.Compute)
	if err != nil {
		t.Fatal(err)
	}

	p := &fakeProvider{kind: config.ProviderFirecracker, live: map[string]*provider.Instance{
		instance: {ID: instance, Name: instance, Running: false},
	}}
	a, node := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, p, nil)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, cmd, false)

	if res.OK || res.Workspace == nil || res.Workspace.NothingStarted ||
		!strings.Contains(res.Error, "neither started nor absent") {
		t.Errorf("the build was answered %+v (%s), want could-not-tell", res.Workspace, res.Error)
	}

	if len(p.launched) != 0 || len(p.destroyAttempts) != 0 {
		t.Errorf("a backend without the end launched %v and destroyed %v, want nothing", p.launched,
			p.destroyAttempts)
	}
}

// A BUILD ASKED AGAIN OVER AN INSTANCE ITS BACKEND CANNOT SAY IS NOT RUNNING ENDS NOTHING (#2383): observed
// running, it is answered started; running as could-not-tell, it is could-not-tell; neither is ended or launched
// over.
func TestABuildAskedAgainEndsNothingThatMayRun(t *testing.T) {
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

			if calls := host.callsMade(); len(calls) != 0 || len(host.destroyAttempts) != 0 {
				t.Errorf("a start over an instance that may run asked %v and destroyed %v", calls, host.destroyAttempts)
			}

			switch {
			case observed && !res.OK:
				t.Errorf("a start over one observed running = %+v (%s), want it answered started", res.Workspace,
					res.Error)
			case !observed && (res.OK || res.Workspace == nil || res.Workspace.NothingStarted ||
				!strings.Contains(res.Error, "cannot be told")):
				t.Errorf("a start over one running as could-not-tell = %+v (%s), want could-not-tell", res.Workspace,
					res.Error)
			}
		})
	}
}
