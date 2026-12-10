package node

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

// AN APPLICATION'S BUILD IS REFUSED WHAT A WORKSPACE IS (#1454), whatever its list: its policy
// refuses as a workspace's does, with the deny list its plane sent, and with none when it sent
// none; a deny list naming no network builds nothing.
func TestAnApplicationsBuildIsRefusedWhatAWorkspaceIs(t *testing.T) {
	t.Parallel()

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: web}\n" +
		"build:\n  egress: [registry.npmjs.org]\nservices:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	enc, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	app := provider.GoldenApplication{Declaration: string(enc)}

	policy, _, err := buildOf(app, nil, []string{"198.51.100.0/24"})
	if err != nil {
		t.Fatal(err)
	}

	if !policy.Refuses() || !slices.Equal(policy.Deny(), []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}) {
		t.Errorf("a build's policy refuses %t, denying %v, want refusing the plane's deny list", policy.Refuses(),
			policy.Deny())
	}

	if !policy.AllowsName("registry.npmjs.org") {
		t.Error("a refusing build no longer reaches what its list names")
	}

	none, _, err := buildOf(app, nil, nil)
	if err != nil || !none.Refuses() || len(none.Deny()) != 0 {
		t.Errorf("a build with no deny list: refuses %t, denying %v (%v), want refusing all the same",
			none != nil && none.Refuses(), none.Deny(), err)
	}

	if _, _, err := buildOf(app, nil, []string{"not a network"}); err == nil {
		t.Error("a deny list naming no network was built")
	}
}

// learningBuildHost is a buildHost on a node that learns its own address; learned says it has.
type learningBuildHost struct {
	*buildHost

	learned bool
}

func (h learningBuildHost) OwnAddress() (bool, bool) { return true, h.learned }

// A NODE STILL LEARNING ITS OWN ADDRESS STARTS NO APPLICATION'S BUILD, AND SAYS IT WAS NOT
// ATTEMPTED (#1454, #1511): its egress refuses the build that address as a workspace's, and an answer
// of nothing started alone would fail the golden; once it has learned one the same build starts. A
// build of the image alone, refused nothing of the kind, is not held for it.
func TestANodeStillLearningItsOwnAddressAttemptsNoApplicationsBuild(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		learned, application bool
	}{{false, true}, {true, true}, {false, false}} {
		host := &buildHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker,
			live: map[string]*provider.Instance{}}}}
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, learningBuildHost{host, c.learned}, nil)

		cmd := aBuild()
		if c.application {
			cmd.Application = anApplication(t)
		}

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, cmd, false)

		switch {
		case !c.learned && c.application && (res.OK || res.Workspace == nil || !res.Workspace.NotAttempted ||
			!res.Workspace.NothingStarted || !strings.Contains(res.Error, "cannot vouch for refusing it") ||
			len(host.fakeProvider.launched) != 0):
			t.Errorf("a node still learning its address answered an application's build %+v (%s) after %d starts",
				res.Workspace, res.Error, len(host.fakeProvider.launched))
		case (c.learned || !c.application) && (!res.OK || len(host.fakeProvider.launched) != 1):
			t.Errorf("learned %t, an application %t: the build answered %+v (%s) after %d starts, want one",
				c.learned, c.application, res.Workspace, res.Error, len(host.fakeProvider.launched))
		}
	}
}
