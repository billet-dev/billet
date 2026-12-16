package app

import (
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// A BROWSER GOLDEN'S BUILD IS LAUNCHED SAYING SO, AND ITS GOLDEN RECORDS WHAT ITS BUILDER SAID OF
// CHROME'S DIRECTORY (#1109): verified only where a process whose pairing carries the word says it;
// unverified where it says otherwise or is below that wire, its node and guest checking nothing; and
// a golden that is no browser golden's records nothing and is launched saying nothing.
func TestABrowserGoldenRecordsWhatItsBuilderSaidOfChrome(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		kind   workspace.GoldenKind
		speaks int
		says   string
		want   workspace.GoldenChrome
	}{
		"verified":                {kind: workspace.GoldenBrowser, speaks: nodeapi.VersionChromeCheck, says: nodeapi.ChromeVerified, want: workspace.GoldenChromeVerified},
		"compared none":           {kind: workspace.GoldenBrowser, speaks: nodeapi.VersionChromeCheck, says: nodeapi.ChromeUnverified, want: workspace.GoldenChromeUnverified},
		"said nothing":            {kind: workspace.GoldenBrowser, speaks: nodeapi.VersionChromeCheck, want: workspace.GoldenChromeUnverified},
		"verified below the wire": {kind: workspace.GoldenBrowser, speaks: nodeapi.VersionChromeCheck - 1, says: nodeapi.ChromeVerified, want: workspace.GoldenChromeUnverified},
		"a repository's golden":   {kind: workspace.GoldenRepository, speaks: nodeapi.VersionChromeCheck, says: nodeapi.ChromeVerified},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctl, a, wire := controllerOver(t)
			ctx := t.Context()

			// A NODE THAT RUNS BROWSERS, as a browser golden's build is placed only on one.
			epoch, err := a.RegisterNode(ctx, alloc.NodeRegistration{
				Name: ctlNode, Provider: config.ProviderFirecracker, VCPU: 16, Memory: 64 * config.GiB,
				WireMin: nodeapi.MinVersion, WireMax: alloc.WorkspaceWireVersion, WireVersion: alloc.WorkspaceWireVersion,
				RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: ctlStore, SuspendsWorkspaces: true, RunsBrowsers: true,
			})
			if err != nil {
				t.Fatalf("RegisterNode: %v", err)
			}

			req := alloc.GoldenBuildRequest{Kind: c.kind, Image: "img@g1", VCPU: 2, Memory: 4 * config.GiB,
				RequestedBy: "test"}
			if c.kind == workspace.GoldenRepository {
				req.Scope, req.RepositoryID = "acme/web", 7777
			}

			g, _, err := a.RequestGoldenBuild(ctx, req)
			if err != nil {
				t.Fatalf("RequestGoldenBuild: %v", err)
			}

			wire.mu.Lock()
			wire.epoch = epoch
			wire.captures = true
			wire.chrome = c.says
			wire.wires = map[string]int{ctlNode: c.speaks}
			wire.mu.Unlock()

			passes(t, ctl, 3)

			back, err := a.Golden(ctx, g.ID)
			if err != nil {
				t.Fatal(err)
			}

			if back.State == workspace.GoldenBuilding || back.State == workspace.GoldenFailed {
				t.Fatalf("the golden is %s (%q), want it captured", back.State, back.Detail)
			}

			if back.Chrome != c.want {
				t.Errorf("the golden records %q of Chrome, want %q", back.Chrome, c.want)
			}

			wire.mu.Lock()
			defer wire.mu.Unlock()

			var builds int

			for _, cmd := range wire.asked {
				if cmd.Kind != nodeapi.CommandGoldenBuild || cmd.Workspace == nil {
					continue
				}

				builds++

				if browser := c.kind == workspace.GoldenBrowser; cmd.Workspace.BrowserGolden != browser {
					t.Errorf("the build was launched saying it builds a browser golden %v, want %v",
						cmd.Workspace.BrowserGolden, browser)
				}
			}

			if builds == 0 {
				t.Error("the golden's build was never launched")
			}
		})
	}
}
