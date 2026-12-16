package workspacectl

import (
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// ONLY A BROWSER GOLDEN'S BUILD ON FIRECRACKER CHECKS CHROME'S DIRECTORY (#1109): another backend's
// browser golden has no hold that checks it, and records nothing of Chrome rather than unverified;
// another kind of golden on Firecracker checks nothing either.
func TestOnlyAFirecrackerBrowserGoldenChecksChrome(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		g    workspace.Golden
		want bool
	}{
		"a Firecracker browser golden": {workspace.Golden{Kind: workspace.GoldenBrowser, Provider: config.ProviderFirecracker}, true},
		"a Lambda MicroVM browser golden": {workspace.Golden{Kind: workspace.GoldenBrowser,
			Provider: config.ProviderLambdaMicroVM}, false},
		"a Firecracker repository golden": {workspace.Golden{Kind: workspace.GoldenRepository,
			Provider: config.ProviderFirecracker}, false},
	} {
		if got := checksChrome(c.g); got != c.want {
			t.Errorf("%s: checks Chrome %v, want %v", name, got, c.want)
		}
	}
}
