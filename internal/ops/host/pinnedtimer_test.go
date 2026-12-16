package host

import (
	"bytes"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// A PINNED HOST'S UPGRADE TIMER DOES NOTHING (#2201): on a control plane that runs no job and
// pins its release with `automatic: false`, as the browser-deployment module renders it,
// billet-upgrade.timer's run answers nothing to do from the configuration alone, before any
// lock; with automatic left on, the same plane's timer goes on to the recorded rollout.
func TestAPinnedPlaneWithoutJobsHoldsItsUpgradeTimer(t *testing.T) {
	t.Parallel()

	off, jobs := false, false

	var out bytes.Buffer

	pinned := &config.Config{
		Server:  &config.ServerConfig{Jobs: &jobs},
		Release: &config.ReleaseConfig{Version: "v0.79.0", Automatic: &off},
	}

	// THROUGH THE TIMER'S OWN ENTRY, which answers before any lock or host path, so a guard dropped
	// from it is seen here.
	if err := hostUpgradeFromRollout(t.Context(), cli.Env{Stdout: &out}, pinned, "", false); err != nil {
		t.Fatalf("the upgrade timer's run on a pinned plane failed: %v", err)
	}

	if !strings.Contains(out.String(), "release.automatic is false on this host") {
		t.Errorf("the timer held without saying why: %q", out.String())
	}

	automatic := &config.Config{Server: &config.ServerConfig{Jobs: &jobs},
		Release: &config.ReleaseConfig{Version: "v0.79.0"}}

	if !rolloutTimerApplies(cli.Env{Stdout: &out}, automatic) {
		t.Error("the upgrade timer holds on a plane without jobs whose updates are automatic")
	}
}
