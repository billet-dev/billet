package app

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// A BUILD ITS NODE CLOSED FAILS AT ONCE, IN ITS NODE'S WORDS (#1487): its hold answered unfit for a
// reason its node decided fails the golden saying what the node did, never as a refusal of its
// guest's, through the unfit path, and nothing of it is captured.
func TestABuildItsNodeClosedFailsInItsNodesWords(t *testing.T) {
	t.Parallel()

	const want = "its node closed its build's guest: something other than billet removed the build's network " +
		"rules and they could not be put back"

	h := newAppBuild(t)
	g, _ := h.request(t)

	h.launchAndHear(t)
	h.pass(t)

	h.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitEgressUnrestored})
	h.pass(t)
	h.pass(t)

	got := h.golden(t, g.ID)
	if got.State != workspace.GoldenFailed || !strings.HasPrefix(got.Detail, want) ||
		strings.Contains(got.Detail, "its guest refused") || h.wire.count(nodeapi.CommandGoldenCapture) != 0 {
		t.Errorf("the golden is %s (%q) after %d captures, want failed saying %q and none", got.State, got.Detail,
			h.wire.count(nodeapi.CommandGoldenCapture), want)
	}
}
