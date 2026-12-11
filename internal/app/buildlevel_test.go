package app

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// declaringLevel is a golden build of acme/web whose build is buildLines.
func declaringLevel(t *testing.T, buildLines string) alloc.GoldenBuildRequest {
	t.Helper()

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"build:\n" + buildLines + "services:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	encoded, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	req := anApplicationRequest(t)
	req.Application = string(encoded)

	return req
}

// packagesCeiling is a limited configured network listing mirror.example and adding the package
// managers' hosts.
func packagesCeiling() *config.WorkspacesConfig {
	on := true

	return &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"mirror.example"}},
			Level: config.EgressLimited, PackageManagers: &on}}
}

const limitedWithPackages = "  level: limited\n  egress: [mirror.example]\n"

// A BUILD NAMING ITS OWN LEVEL IS LAUNCHED ONLY WHERE IT IS READ (#1454): never placed on a host
// below VersionBuildLevel, which would refuse its declaration unread; failed saying why when its
// host's process is found below it at its launch; and at it, launched carrying the package
// managers' hosts this plane checked after its own list, at its wire.
func TestABuildNamingItsLevelIsLaunchedOnlyWhereItIsRead(t *testing.T) {
	t.Parallel()

	unplaced := newAppBuildOver(t, nodeapi.VersionBuildLevel-1, packagesCeiling())

	if _, _, err := unplaced.a.RequestGoldenBuild(t.Context(), declaringLevel(t, limitedWithPackages)); !errors.Is(err, alloc.ErrNoCapacity) ||
		!strings.Contains(err.Error(), fmt.Sprintf("no host that builds goldens at wire %d or newer has",
			nodeapi.VersionBuildLevel)) {
		t.Errorf("a build naming its level with only a host below its wire: RequestGoldenBuild = %v, want no capacity",
			err)
	}

	below := newAppBuildOver(t, nodeapi.VersionBuildLevel, packagesCeiling())

	g, _, err := below.a.RequestGoldenBuild(t.Context(), declaringLevel(t, limitedWithPackages))
	if err != nil {
		t.Fatal(err)
	}

	below.wire.mu.Lock()
	below.wire.wires[ctlNode] = nodeapi.VersionBuildLevel - 1
	below.wire.mu.Unlock()

	below.pass(t)

	if got := below.golden(t, g.ID); got.State != workspace.GoldenFailed ||
		!strings.Contains(got.Detail, fmt.Sprintf("names build.level or build.package_managers, and its host's node "+
			"process speaks wire %d, below the %d", nodeapi.VersionBuildLevel-1, nodeapi.VersionBuildLevel)) ||
		below.wire.count(nodeapi.CommandGoldenBuild) != 0 {
		t.Errorf("below the level's wire: the golden is %s (%q), %d launches", got.State, got.Detail,
			below.wire.count(nodeapi.CommandGoldenBuild))
	}

	at := newAppBuildOver(t, nodeapi.Version, packagesCeiling())

	if _, _, err := at.a.RequestGoldenBuild(t.Context(), declaringLevel(t, limitedWithPackages)); err != nil {
		t.Fatal(err)
	}

	at.launchAndHear(t)

	launch := at.lastAsked(nodeapi.CommandGoldenBuild)
	if launch == nil || launch.Application == nil || len(launch.Application.BuildHosts) < 2 ||
		launch.Application.BuildHosts[0] != "mirror.example" || !slices.Contains(launch.Application.BuildHosts, "pypi.org") {
		t.Fatalf("the build was launched as %+v, want it carrying its list and then the package managers' hosts", launch)
	}

	if err := launch.Application.Check(); err != nil {
		t.Errorf("the launch's application does not pass its own check: %v", err)
	}

	at.wire.mu.Lock()
	floor := at.wire.floors[nodeapi.CommandGoldenBuild]
	at.wire.mu.Unlock()

	if floor != nodeapi.VersionBuildLevel {
		t.Errorf("the launch was held to wire %d, want %d", floor, nodeapi.VersionBuildLevel)
	}
}

// A BUILD'S OWN LEVEL IS HELD TO THE CEILING AT ITS LAUNCH (#1454): a full build recorded under a
// ceiling that no longer reaches every public destination fails, and nothing is launched; under a
// full one it is launched carrying no list.
func TestABuildsLevelIsHeldToTheCeilingAtItsLaunch(t *testing.T) {
	t.Parallel()

	cfg := &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}, Level: config.EgressFull}}

	narrowed := newAppBuildOver(t, nodeapi.Version, cfg)

	g, _, err := narrowed.a.RequestGoldenBuild(t.Context(), declaringLevel(t, "  level: full\n"))
	if err != nil {
		t.Fatal(err)
	}

	cfg.Network.Level = config.EgressLimited

	narrowed.pass(t)

	if got := narrowed.golden(t, g.ID); got.State != workspace.GoldenFailed ||
		!strings.Contains(got.Detail, "level full reaches further") || narrowed.wire.count(nodeapi.CommandGoldenBuild) != 0 {
		t.Errorf("a full build under a narrowed ceiling: the golden is %s (%q), %d launches", got.State, got.Detail,
			narrowed.wire.count(nodeapi.CommandGoldenBuild))
	}

	open := newAppBuildOver(t, nodeapi.Version, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}, Level: config.EgressFull}})

	// NAMING A REGISTRY TOO, whose hosts a full build's reach already holds: no list is sent all the same.
	if _, _, err := open.a.RequestGoldenBuild(t.Context(),
		declaringLevel(t, "  level: full\n  registries: [docker-hub]\n")); err != nil {
		t.Fatal(err)
	}

	open.launchAndHear(t)

	if launch := open.lastAsked(nodeapi.CommandGoldenBuild); launch == nil || launch.Application == nil ||
		len(launch.Application.BuildHosts) != 0 {
		t.Errorf("a full build was launched as %+v, want it carrying no list", launch)
	}
}
