package scripts_test

import (
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// THE LOCAL LIFECYCLE RUN HOLDS AN APP'S KEY, so it is started by nothing a pull request
// or a fork controls, its token reads the code and no more, one step is handed the key, and
// its scale set and the key go however it ends.
func TestTheLocalLifecycleRunKeepsItsKey(t *testing.T) {
	t.Parallel()

	body, err := os.ReadFile("../.github/workflows/local-lifecycle.yml")
	if err != nil {
		t.Fatal(err)
	}

	var w struct {
		On          map[string]yaml.Node `yaml:"on"`
		Permissions map[string]string    `yaml:"permissions"`
		Jobs        map[string]struct {
			If          string `yaml:"if"`
			Concurrency struct {
				Group  string `yaml:"group"`
				Cancel bool   `yaml:"cancel-in-progress"`
			} `yaml:"concurrency"`
			Environment string            `yaml:"environment"`
			Permissions map[string]string `yaml:"permissions"`
			Steps       []struct {
				Name string            `yaml:"name"`
				Uses string            `yaml:"uses"`
				With map[string]string `yaml:"with"`
				If   string            `yaml:"if"`
				Run  string            `yaml:"run"`
				Env  map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(body, &w); err != nil {
		t.Fatal(err)
	}

	if on := slices.Sorted(maps.Keys(w.On)); !slices.Equal(on, []string{"push", "schedule", "workflow_dispatch"}) {
		t.Errorf("the run is started by %q", on)
	}

	var push struct {
		Branches []string `yaml:"branches"`
	}

	node := w.On["push"]
	if err := node.Decode(&push); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(push.Branches, []string{"main"}) {
		t.Errorf("a push to %q starts the run", push.Branches)
	}

	if w.Permissions == nil || len(w.Permissions) != 0 {
		t.Errorf("the workflow's own permissions are %v, want none", w.Permissions)
	}

	job, ok := w.Jobs["lifecycle"]
	if !ok || len(w.Jobs) != 1 {
		t.Fatalf("the workflow's jobs are %q", slices.Sorted(maps.Keys(w.Jobs)))
	}

	if job.Concurrency.Group != "local-lifecycle" || job.Concurrency.Cancel {
		t.Errorf("runs share %+v, want one at a time and none cancelled", job.Concurrency)
	}

	if job.If != "github.ref == 'refs/heads/main'" {
		t.Errorf("the job runs if %q", job.If)
	}

	if job.Environment != "acceptance" || !maps.Equal(job.Permissions, map[string]string{"contents": "read"}) {
		t.Errorf("the job runs in %q with %v", job.Environment, job.Permissions)
	}

	if n := len(regexp.MustCompile(`\bsecrets\b *[^A-Z ]`).FindAll(body, -1)); n != 1 {
		t.Errorf("the workflow reads %d secrets, want the key alone and once", n)
	}

	steps := map[string]int{}
	for i, s := range job.Steps {
		steps[s.Name] = i

		if strings.Contains(s.Env["KEY"], "secrets.ACCEPTANCE_APP_KEY") != (s.Name == "Write the configuration and the key") {
			t.Errorf("the step %q is handed %v", s.Name, s.Env)
		}

		if regexp.MustCompile(`set -[a-z]*x|xtrace|sh -[a-z]*x`).MatchString(s.Run) {
			t.Errorf("the step %q prints its commands", s.Name)
		}

		if strings.Contains(s.Uses, "artifact") || s.With["ref"] != "" {
			t.Errorf("a step uses %s with %v", s.Uses, s.With)
		}
	}

	before, drive := steps["Remove a scale set an earlier run left"], steps["Drive billet local up, status and down under systemd"]
	after, key := steps["Remove this run's scale set"], steps["Remove the key"]

	if before == 0 || before > drive || drive > after || after > key || key != len(job.Steps)-1 {
		t.Fatalf("the steps run in the order %v", steps)
	}

	const teardown = `"$RUNNER_TEMP/lifecycle/billet" teardown --tier "$TIER" --yes`
	if !strings.Contains(job.Steps[before].Run, teardown) || !strings.Contains(job.Steps[after].Run, teardown) {
		t.Error("the run does not remove its scale set both before and after")
	}

	script, err := os.ReadFile("test-systemd-lifecycle.sh")
	if err != nil {
		t.Fatal(err)
	}

	// THE CONTAINER FIRST, by the name the test gives it: a control plane still running in it
	// would make the scale set again.
	container := regexp.MustCompile(`(?m)^name=(\S+)$`).FindStringSubmatch(string(script))
	if container == nil {
		t.Fatal("test-systemd-lifecycle.sh names no container")
	}

	gone := strings.Index(job.Steps[after].Run, "docker rm -f "+container[1]+" ")
	if gone < 0 || gone > strings.Index(job.Steps[after].Run, teardown) {
		t.Errorf("the last teardown does not remove the container %s first", container[1])
	}

	if job.Steps[after].If != "${{ always() && steps.lifecycle.outcome != 'skipped' }}" || job.Steps[key].If != "always()" {
		t.Errorf("a cancelled run skips its cleanup: %q, %q", job.Steps[after].If, job.Steps[key].If)
	}
}
