package node

import (
	"testing"

	"github.com/billet-dev/billet/internal/guesthold"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// A BUILD UNFIT AT ITS HOLD SAYS WHAT ITS BUILD SAID, made text the wire carries: what its guest
// answered, every byte that is not UTF-8 and every control character but a newline and a tab
// replaced, its last nodeapi.MaxHoldOutput bytes; a held build says nothing, whatever its
// backend answered.
func TestABuildUnfitAtItsHoldSaysWhatItSaid(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		hold provider.GoldenHold
		want string
	}{
		"unfit, saying lines": {
			provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedBuild,
				Output: []byte("== running the warm-up\n\x1b[31mnpm ERR!\xff\n")},
			"== running the warm-up\n\ufffd[31mnpm ERR!\ufffd\n",
		},
		"unfit, saying nothing": {
			provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedUnhealthy}, "",
		},
		"held, its backend answering output": {
			provider.GoldenHold{State: provider.HoldHeld, Commit: buildCommit, Digest: buildDigest,
				Output: []byte("anything")},
			"",
		},
	} {
		r, host := buildRunnerWithEgress(t, &fakeEgressHost{})
		host.hold = c.hold

		cmd := aBuild()
		cmd.Application = anApplication(t)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenHeld, cmd, false)
		if !res.OK || res.Workspace.Hold == nil {
			t.Fatalf("%s: answered %+v (%s)", name, res.Workspace, res.Error)
		}

		if got := res.Workspace.Hold.Output; got != c.want {
			t.Errorf("%s: said %q, want %q", name, got, c.want)
		}

		if err := res.Workspace.Hold.Check(); err != nil {
			t.Errorf("%s: the answer does not pass its own check: %v", name, err)
		}
	}
}
