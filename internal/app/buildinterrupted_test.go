package app

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// A BUILD ITS NODE CLOSED FAILS AT ONCE, IN ITS NODE'S WORDS (#1487): its hold answered unfit for a
// reason its node decided fails the golden saying what the node did, never as a refusal of its
// guest's, through the unfit path that stops its builder.
func TestABuildItsNodeClosedFailsInItsNodesWords(t *testing.T) {
	t.Parallel()

	for reason, want := range map[string]string{
		nodeapi.UnfitEgressUnrestored: "its node closed its build's guest: something other than billet removed the " +
			"build's network rules and they could not be put back",
		nodeapi.UnfitRootPoolFull: "its node closed its build's guest: the node's root pool filled",
	} {
		h := newAppBuild(t)
		g, _ := h.request(t)

		h.launchAndHear(t)
		h.pass(t)

		h.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: reason})
		h.pass(t)

		got := h.golden(t, g.ID)
		if got.State != workspace.GoldenFailed || !strings.HasPrefix(got.Detail, want) ||
			strings.Contains(got.Detail, "its guest refused") {
			t.Errorf("%s: the golden is %s (%q), want failed saying %q", reason, got.State, got.Detail, want)
		}
	}
}
