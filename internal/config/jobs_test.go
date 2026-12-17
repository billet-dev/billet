package config

import (
	"strings"
	"testing"
)

// A PLANE THAT RUNS NO JOB HOLDS NO TIER (#2198): `server.jobs: false` loads with no tier and runs no
// job, is refused beside one, and absent or true runs its tiers' jobs as before.
func TestAPlaneThatRunsNoJobHoldsNoTier(t *testing.T) {
	t.Parallel()

	withJobs := func(value string) string {
		return strings.Replace(validConfig, "  max_memory: 480GiB\n", "  max_memory: 480GiB\n  jobs: "+value+"\n", 1)
	}

	tierless, _, found := strings.Cut(withJobs("false"), "tiers:\n")
	if !found {
		t.Fatal("the fixture has no tiers to cut")
	}

	cfg, err := Load(writeConfig(t, tierless))
	if err != nil {
		t.Fatalf("a plane that runs no job, with no tier, was refused: %v", err)
	}

	if cfg.Server.RunsJobs() {
		t.Error("server.jobs: false reads as a plane that runs jobs")
	}

	_, err = Load(writeConfig(t, withJobs("false")))
	if err == nil || !strings.Contains(err.Error(), "server.jobs is false, so this control plane runs no job, "+
		"and it names 2 tiers") {
		t.Errorf("a plane that runs no job, with tiers, answered %v; want refused naming its tiers", err)
	}

	for name, text := range map[string]string{"absent": validConfig, "true": withJobs("true")} {
		cfg, err := Load(writeConfig(t, text))
		if err != nil || !cfg.Server.RunsJobs() {
			t.Errorf("%s: %v, runs jobs %v; want a plane that runs its tiers' jobs", name, err,
				err == nil && cfg.Server.RunsJobs())
		}
	}

	var none *ServerConfig
	if !none.RunsJobs() {
		t.Error("no server block reads as one that runs no job")
	}
}
