package node

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/goldenspec"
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
