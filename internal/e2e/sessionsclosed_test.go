package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	billetgithub "github.com/billet-dev/billet/internal/github"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider/simulated"
	"github.com/billet-dev/billet/internal/scaleset"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// THE ASSEMBLED CONTROL PLANE RECORDS ITS CLOSES (#2629): a planned stop leaves, in the identity
// directory, what the next start judges its time without sessions by.
func TestAPlannedStopLeavesItsClosesForTheNextStart(t *testing.T) {
	dir := t.TempDir()
	ledgertest.Seed(t, dir)

	p := newPlane(t)

	client, err := scaleset.New(scaleset.Config{
		Target: billetgithub.OrganizationTarget("acme"), GitHubURL: p.URL, ClientID: "12345",
		InstallationID: 67890, PrivateKey: p.PrivateKeyPEM(), AppID: 12345, APIURL: p.URL + "/api/v3",
	}, nil)
	if err != nil {
		t.Fatalf("scaleset.New: %v", err)
	}

	tiers := []config.Tier{{
		Label: testTier, Provider: config.ProviderSimulated, VCPU: 2, Memory: 2 * config.GiB,
		Disk: 10 * config.GiB, Image: "simulated", RunnerGroup: testGroup, GuestOS: config.GuestLinux,
		Trust: config.WorkloadTrusted, Workflows: []string{"acme/test/.github/workflows/e2e.yml@refs/heads/main"},
		Command: simulated.RunFor(simulatedRunsFor),
	}}
	targets := []app.Target{{Config: config.GitHubTarget{Name: config.DefaultTargetName, Org: "acme"}, Client: client}}

	first := openAssembled(t, harnessConfig(dir, 8, 16*config.GiB, tiers), targets, &app.Steering{Owner: harnessOwner})
	stop := runScheduler(t, first)

	waitUntil(t, "the tier's session to be polled", func() bool { return len(p.Calls("/queue")) > 0 })
	stop()

	body, err := os.ReadFile(filepath.Join(dir, "sessions-closed.json"))
	if err != nil || !strings.Contains(string(body), `"tier":"`+testTier+`"`) {
		t.Errorf("the stop left %q, %v, want its tier's close", body, err)
	}
}
