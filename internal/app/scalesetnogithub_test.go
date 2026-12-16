package app

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// A CONTROL PLANE THAT SERVES NO GITHUB BUILDS NO SCALE-SET CLIENT (ADR-065), as its configuration
// says; one that runs jobs with no target is still refused.
func TestAControlPlaneWithNoGitHubBuildsNoScaleSetClient(t *testing.T) {
	t.Parallel()

	noJobs := false

	targets, err := NewScaleSetClients(t.Context(), &config.Config{Server: &config.ServerConfig{Jobs: &noJobs}})
	if err != nil || len(targets) != 0 {
		t.Errorf("a control plane with no GitHub built %d clients (%v), want none", len(targets), err)
	}

	if _, err := NewScaleSetClients(t.Context(), &config.Config{Server: &config.ServerConfig{}}); err == nil ||
		!strings.Contains(err.Error(), "no github section") {
		t.Errorf("a control plane that runs jobs with no target answered %v, want refused", err)
	}
}
