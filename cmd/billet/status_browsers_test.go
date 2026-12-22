package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// THE STATUS SAYS WHAT BROWSER SESSIONS HOLD (ADR-065): each state counted and the applications
// they are of; none open said only where browsers are configured, and nothing otherwise.
func TestStatusSaysWhatBrowserSessionsHold(t *testing.T) {
	t.Parallel()

	if got := browserStatusLine(nil, false); got != "" {
		t.Errorf("with no browsers configured and none open the status printed %q", got)
	}

	if got := browserStatusLine(nil, true); got != "browsers  none open" {
		t.Errorf("with browsers configured and none open the status printed %q", got)
	}

	open := []browser.Session{
		{ApplicationID: "a", State: browser.StateRunning},
		{ApplicationID: "a", State: browser.StateRunning},
		{ApplicationID: "b", State: browser.StateStarting},
		{ApplicationID: "c", State: browser.StateReleasing},
	}

	got := browserStatusLine(open, false)

	if !strings.Contains(got, "4 open (1 starting, 2 running, 1 releasing) for 3 application(s)") {
		t.Errorf("the status %q does not count each state in the order a session passes them", got)
	}

	many := make([]browser.Session, 0, 12)
	for range 10 {
		many = append(many, browser.Session{ApplicationID: "a", State: browser.StateRunning})
	}

	many = append(many, browser.Session{ApplicationID: "a", State: browser.StateStarting},
		browser.Session{ApplicationID: "a", State: browser.StateStarting})

	if got := browserStatusLine(many, true); !strings.Contains(got, "(2 starting, 10 running)") {
		t.Errorf("the status %q orders its states by their text, not their order", got)
	}
}

// `billet status` SAYS A DEPLOYMENT WITH NO GITHUB SERVES NONE AND WHAT ITS SESSIONS HOLD (ADR-065),
// driven through cmdStatus on the configuration an operator writes, where its tiers would have been.
func TestStatusCommandSaysADeploymentWithNoGitHubRunsApplicationsAlone(t *testing.T) {
	stateDir := ledgertest.Dir(t)

	path := filepath.Join(t.TempDir(), "billet.yaml")
	body := "server:\n  listen: 127.0.0.1:7717\n  state_dir: " + stateDir + "\n  max_vcpu: 8\n" +
		"  max_memory: 32GiB\n  jobs: false\n  browsers:\n    golden_images: [ubuntu-2404-x64@verified]\n"

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	out := capture(t, func() {
		if err := cmdStatus(t.Context(), processEnv(), []string{"--config", path}); err != nil {
			t.Errorf("status: %v", err)
		}
	})

	for _, want := range []string{"github    none: this control plane serves no GitHub", "browsers  none open"} {
		if !strings.Contains(out, want) {
			t.Errorf("status does not say %q:\n%s", want, out)
		}
	}
}

// THE LINE WHERE THE TIERS ARE SAYS WHAT A CONTROL PLANE SERVES: no GitHub, no job, or, for one that
// runs jobs, nothing.
func TestStatusSaysWhatAControlPlaneServes(t *testing.T) {
	t.Parallel()

	noJobs := false
	withGitHub := &config.GitHubConfig{Org: "acme", AppID: 1, InstallationID: 2}

	for name, tc := range map[string]struct {
		cfg  *config.Config
		want string
	}{
		"no GitHub": {&config.Config{Server: &config.ServerConfig{Jobs: &noJobs}},
			"github    none: this control plane serves no GitHub"},
		"GitHub, no job": {&config.Config{GitHub: withGitHub, Server: &config.ServerConfig{Jobs: &noJobs}},
			"jobs      none: server.jobs is false"},
		"GitHub and jobs": {&config.Config{GitHub: withGitHub, Server: &config.ServerConfig{}}, ""},
	} {
		got := servedLine(tc.cfg)
		if (tc.want == "" && got != "") || !strings.HasPrefix(got, tc.want) {
			t.Errorf("%s: the status said %q, want %q", name, got, tc.want)
		}
	}
}
