package host

import (
	"os"
	"strings"
	"testing"
)

// A PLANE THAT RUNS NO JOB SAYS SO (#2198): `billet check` of a control plane's file with
// `server.jobs: false` and no tier says it runs no job beside its tiers line, and one that runs
// jobs says nothing of it.
func TestCheckSaysAPlaneRunsNoJob(t *testing.T) {
	t.Setenv("BILLET_MAINTENANCE", "")
	stubGitHubUnverifiable(t)

	withTiers := writeCheckConfig(t)

	full, err := os.ReadFile(withTiers)
	if err != nil {
		t.Fatal(err)
	}

	body, _, found := strings.Cut(string(full), "tiers:")
	if !found {
		t.Fatalf("the fixture has no tiers to cut:\n%s", full)
	}

	noJobs := strings.Replace(body, "  max_memory: 32GiB\n", "  max_memory: 32GiB\n  jobs: false\n", 1)
	if err := os.WriteFile(withTiers+".nojobs.yaml", []byte(noJobs), 0o600); err != nil {
		t.Fatal(err)
	}

	// WHATEVER ELSE THE CHECK ANSWERS of a fixture with no node, what it says of jobs is what is held.
	var checkErr error

	out := capture(t, func() {
		checkErr = Check(t.Context(), processEnv(), []string{"--config", withTiers + ".nojobs.yaml"})
	})
	if !strings.Contains(out, "\njobs     none: server.jobs is false, so this control plane runs no GitHub Actions job\n") ||
		!strings.Contains(out, "\ntiers    0\n") {
		t.Errorf("a plane that runs no job was not said to (%v):\n%s", checkErr, out)
	}

	out = capture(t, func() { checkErr = Check(t.Context(), processEnv(), []string{"--config", withTiers}) })
	if strings.Contains(out, "\njobs     ") || !strings.Contains(out, "\ntiers    1\n") {
		t.Errorf("a plane that runs jobs said otherwise (%v):\n%s", checkErr, out)
	}
}
