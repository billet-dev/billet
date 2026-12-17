package config

import (
	"strings"
	"testing"
)

// noGitHubConfig is validConfig with no github section and no tier, its server running no job,
// and extra under server.
func noGitHubConfig(t *testing.T, extra string) string {
	t.Helper()

	head, _, found := strings.Cut(validConfig, "tiers:\n")
	if !found {
		t.Fatal("the fixture has no tiers to cut")
	}

	before, after, found := strings.Cut(head, "github:\n")
	if !found {
		t.Fatal("the fixture has no github section to cut")
	}

	_, rest, found := strings.Cut(after, "node:\n")
	if !found {
		t.Fatal("the fixture has no node section after github")
	}

	return strings.Replace(before, "  max_memory: 480GiB\n", "  max_memory: 480GiB\n  jobs: false\n"+extra, 1) +
		"node:\n" + rest
}

// keysOnlyEdge is an edge that serves applications' keys alone, and more under it.
const keysOnlyEdge = "  edge:\n    listen: 127.0.0.1:7718\n    public_url: http://127.0.0.1:7718\n" +
	"    applications: {}\n"

// A CONTROL PLANE THAT SERVES NO GITHUB IS ONE THAT RUNS NO JOB (ADR-065): its configuration names
// no github section and no target only beside server.jobs: false, and runs applications alone.
func TestAControlPlaneServesNoGitHubOnlyWhenItRunsNoJob(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, noGitHubConfig(t, "")))
	if err != nil {
		t.Fatalf("a control plane that runs no job and serves no GitHub was refused: %v", err)
	}

	if !cfg.ServesNoGitHub() || len(cfg.GitHubTargets()) != 0 {
		t.Errorf("it reads as serving GitHub: %v, %d targets", cfg.ServesNoGitHub(), len(cfg.GitHubTargets()))
	}

	withJobs := strings.Replace(noGitHubConfig(t, ""), "  jobs: false\n", "", 1)
	if _, err := Load(writeConfig(t, withJobs)); err == nil || !strings.Contains(err.Error(), "server.jobs: false") {
		t.Errorf("a control plane that runs jobs with no GitHub answered %v; want refused naming server.jobs", err)
	}

	if served, err := Load(writeConfig(t, validConfig)); err != nil || served.ServesNoGitHub() {
		t.Errorf("a control plane with GitHub reads as serving none: %v", err)
	}
}

// WHAT IS GITHUB'S BY NATURE IS REFUSED WHERE THERE IS NO GITHUB (ADR-065), each block named.
func TestWhatIsGitHubsIsRefusedWhereThereIsNoGitHub(t *testing.T) {
	t.Parallel()

	for block, extra := range map[string]string{
		"server.workspaces":            "  workspaces:\n    golden_images: [ubuntu-2404-x64]\n",
		"server.pull_request_comments": "  pull_request_comments: {}\n",
		"server.agent_auth":            "  agent_auth: {}\n",
		"server.ssh_gateway":           "  ssh_gateway: {listen: 0.0.0.0:2222}\n",
		"server.token_broker":          "  token_broker: {}\n",
		"server.edge.github":           keysOnlyEdge + "    github: {client_id: Iv1.abc}\n",
		"server.edge.tokens":           keysOnlyEdge + "    tokens: {}\n",
		"server.edge.fleet":            keysOnlyEdge + "    fleet: {}\n",
		"server.edge.oidc": keysOnlyEdge + "    oidc:\n      - name: corp\n        issuer: https://id.example.com\n" +
			"        audience: billet\n        grant: {owners: [acme]}\n",
	} {
		t.Run(block, func(t *testing.T) {
			t.Parallel()

			_, err := Load(writeConfig(t, noGitHubConfig(t, extra)))
			if err == nil || !strings.Contains(err.Error(), block) || !strings.Contains(err.Error(), "serves no GitHub") {
				t.Errorf("%s with no GitHub answered %v; want it refused as GitHub's", block, err)
			}
		})
	}
}

// AN EDGE THAT SERVES NO GITHUB SERVES APPLICATIONS' KEYS ALONE (ADR-065): it is taken with their
// keys and nothing a person signs in to, refused without them, and refused beside previews or push.
func TestAnEdgeThatServesNoGitHubServesApplicationsAlone(t *testing.T) {
	t.Parallel()

	if _, err := Load(writeConfig(t, noGitHubConfig(t, keysOnlyEdge))); err != nil {
		t.Errorf("an edge for applications alone with no GitHub was refused: %v", err)
	}

	bare := strings.Replace(keysOnlyEdge, "    applications: {}\n", "", 1)

	for name, tc := range map[string]struct {
		extra string
		want  string
	}{
		"no applications": {bare, "serves applications' keys alone, and names none"},
		"previews": {keysOnlyEdge + "    previews: {domain: preview.example.com}\n",
			"signs nobody in to see a workspace's preview"},
		"push": {keysOnlyEdge + "    push: {}\n", "signs nobody in to be sent a notification"},
	} {
		if _, err := Load(writeConfig(t, noGitHubConfig(t, tc.extra))); err == nil ||
			!strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: answered %v; want a refusal naming %s", name, err, tc.want)
		}
	}

	// A WORKSPACES BLOCK HOLDING ITS NETWORK ALONE IS KEPT, for the sessions' egress.
	network := keysOnlyEdge + "  workspaces:\n    network:\n      egress:\n        deny: [10.0.0.0/8]\n"
	if _, err := Load(writeConfig(t, noGitHubConfig(t, network))); err != nil {
		t.Errorf("a workspaces block holding its network alone was refused: %v", err)
	}

	// WITH GITHUB, AN EDGE SIGNING NOBODY IN IS STILL REFUSED, whether its plane runs jobs or not.
	withGitHubNoJobs := strings.Replace(noGitHubConfig(t, keysOnlyEdge), "node:\n",
		"github:\n  org: acme\n  app_id: 12345\n  installation_id: 67890\n"+
			"  private_key_path: /etc/billet/app.pem\nnode:\n", 1)
	if _, err := Load(writeConfig(t, withGitHubNoJobs)); err == nil || !strings.Contains(err.Error(), "neither github nor") {
		t.Errorf("an edge with GitHub, no job and no sign-in answered %v; want refused", err)
	}

	withGitHub := strings.Replace(validConfig, "  max_memory: 480GiB\n", "  max_memory: 480GiB\n"+keysOnlyEdge, 1)
	if _, err := Load(writeConfig(t, withGitHub)); err == nil || !strings.Contains(err.Error(), "neither github nor") {
		t.Errorf("an edge with GitHub targets and no sign-in answered %v; want refused", err)
	}
}

// AN ISSUER'S GRANT FOR THIS DEPLOYMENT'S OPERATORS IS RESERVED (ADR-065, #2203), and refused.
func TestAnIssuersOperatorGrantIsReserved(t *testing.T) {
	t.Parallel()

	issuer := "  edge:\n    listen: 127.0.0.1:7718\n    public_url: http://127.0.0.1:7718\n    oidc:\n" +
		"      - name: corp\n        issuer: https://id.example.com\n        audience: billet\n" +
		"        grant: {operator: true}\n"

	for name, grant := range map[string]string{"alone": "{operator: true}",
		"beside owners": "{operator: true, owners: [acme]}"} {
		text := strings.Replace(validConfig, "  max_memory: 480GiB\n", "  max_memory: 480GiB\n"+
			strings.Replace(issuer, "{operator: true}", grant, 1), 1)

		if _, err := Load(writeConfig(t, text)); err == nil || !strings.Contains(err.Error(), "grant.operator is reserved") {
			t.Errorf("%s: an operator grant answered %v; want it refused as reserved", name, err)
		}
	}
}
