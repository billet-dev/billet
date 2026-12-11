package app

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// denyingCeiling is dockerHubCeiling with a deny list.
func denyingCeiling(deny ...string) *config.WorkspacesConfig {
	cfg := dockerHubCeiling()
	cfg.Network.Deny = deny

	return cfg
}

// EVERY APPLICATION'S BUILD IS LAUNCHED ONLY WHERE IT IS REFUSED WHAT A WORKSPACE IS (#1454),
// naming registries or not: it is never placed on a host below VersionBuildRefusal, which would
// build it on its list alone; one whose host's process is found below it at its launch fails
// saying why and nothing is launched; and one at it is launched carrying the operator's deny list,
// which its node refuses it.
func TestAnApplicationsBuildIsLaunchedOnlyWhereItIsRefused(t *testing.T) {
	t.Parallel()

	unplaced := newAppBuildOver(t, nodeapi.VersionBuildRefusal-1, denyingCeiling())

	if _, _, err := unplaced.a.RequestGoldenBuild(t.Context(), anApplicationRequest(t)); !errors.Is(err, alloc.ErrNoCapacity) ||
		!strings.Contains(err.Error(), fmt.Sprintf("no host that builds goldens at wire %d or newer has",
			nodeapi.VersionBuildRefusal)) {
		t.Errorf("a build with only a host below the refusal's wire: RequestGoldenBuild = %v, want no capacity", err)
	}

	// PLACED AT THE WIRE, ITS PROCESS FOUND BELOW IT AT ITS LAUNCH: a rollback since.
	below := newAppBuildOver(t, nodeapi.VersionBuildRefusal, denyingCeiling())
	g, _ := below.request(t)

	below.wire.mu.Lock()
	below.wire.wires[ctlNode] = nodeapi.VersionBuildRefusal - 1
	below.wire.mu.Unlock()

	below.pass(t)

	if got := below.golden(t, g.ID); got.State != workspace.GoldenFailed ||
		!strings.Contains(got.Detail, fmt.Sprintf("its host's node process speaks wire %d, below the %d that "+
			"refuses a build its host's networks and the deny list", nodeapi.VersionBuildRefusal-1,
			nodeapi.VersionBuildRefusal)) ||
		below.wire.count(nodeapi.CommandGoldenBuild) != 0 {
		t.Errorf("below the refusal's wire: the golden is %s (%q), %d launches", got.State, got.Detail,
			below.wire.count(nodeapi.CommandGoldenBuild))
	}

	at := newAppBuildOver(t, nodeapi.Version, denyingCeiling("198.51.100.0/24", "203.0.113.7/32"))
	at.request(t)
	at.launchAndHear(t)

	launch := at.lastAsked(nodeapi.CommandGoldenBuild)
	if launch == nil || launch.Application == nil ||
		!slices.Equal(launch.Application.Deny, []string{"198.51.100.0/24", "203.0.113.7/32"}) {
		t.Fatalf("the build was launched as %+v, want it carrying the deny list", launch)
	}

	if err := launch.Application.Check(); err != nil {
		t.Errorf("the launch's application does not pass its own check: %v", err)
	}
}
