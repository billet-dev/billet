package app

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// A DEPLOYMENT THAT SERVES NO GITHUB AND SIGNS NOBODY IN SERVES APPLICATIONS' KEYS ALONE (ADR-065):
// its edge is keys-only exactly when its configuration names applications' keys, no target, no
// sign-in App and no issuer; any one of them, and it is an edge people sign in to as before.
func TestAnEdgeWithNoGitHubAndNoSignInServesApplicationsAlone(t *testing.T) {
	t.Parallel()

	noJobs := false

	edgeOf := func(e config.EdgeConfig, github *config.GitHubConfig) *config.Config {
		if e.Applications == nil {
			e.Applications = &config.EdgeApplicationsConfig{}
		}

		return &config.Config{GitHub: github, Server: &config.ServerConfig{Jobs: &noJobs, Edge: &e}}
	}

	issuer := []config.EdgeOIDCIssuer{{Name: "corp", Issuer: "https://id.example.com", Audience: "billet"}}

	for name, tc := range map[string]struct {
		cfg  *config.Config
		want bool
	}{
		"no GitHub and no sign-in": {edgeOf(config.EdgeConfig{}, nil), true},
		"a target":                 {edgeOf(config.EdgeConfig{}, &config.GitHubConfig{Org: "acme", AppID: 1}), false},
		"the sign-in App":          {edgeOf(config.EdgeConfig{GitHub: &config.EdgeGitHubConfig{ClientID: "x"}}, nil), false},
		"an issuer":                {edgeOf(config.EdgeConfig{OIDC: issuer}, nil), false},
		"a further target alone": {&config.Config{Targets: []config.GitHubConfig{{Org: "acme", AppID: 1}},
			Server: &config.ServerConfig{Edge: &config.EdgeConfig{Applications: &config.EdgeApplicationsConfig{}}}}, false},
		"no applications": {&config.Config{Server: &config.ServerConfig{Jobs: &noJobs,
			Edge: &config.EdgeConfig{}}}, false},
		"a plane that runs jobs": {&config.Config{Server: &config.ServerConfig{
			Edge: &config.EdgeConfig{Applications: &config.EdgeApplicationsConfig{}}}}, false},
		"no edge":          {&config.Config{Server: &config.ServerConfig{}}, false},
		"no control plane": {&config.Config{}, false},
	} {
		if got := edgeForApplicationsAlone(tc.cfg); got != tc.want {
			t.Errorf("%s: an edge for applications alone %t, want %t", name, got, tc.want)
		}
	}

	// AND THE EDGE IS SERVED SO, beside a developer's.
	if body := bodyOfFunc(t, "edge.go", "func serveEdge("); !strings.Contains(body,
		"opts.ApplicationsOnly = applicationsOnly || edgeForApplicationsAlone(cfg)") {
		t.Error("serveEdge does not serve an edge for applications alone where its configuration says so")
	}
}
