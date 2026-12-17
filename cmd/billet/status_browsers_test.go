package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/browser"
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

	for _, want := range []string{"4 open", "2 running", "1 starting", "1 releasing", "for 3 application(s)"} {
		if !strings.Contains(got, want) {
			t.Errorf("the status %q does not say %q", got, want)
		}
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
