package scripts_test

import (
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

var (
	groupTimeRow = regexp.MustCompile(`(?m)^    #   ([a-z-]+) +([0-9]+)$`)
	groupNamed   = regexp.MustCompile(`matrix\.group == '([^']*)'`)
	groupList    = regexp.MustCompile(`contains\(fromJSON\('(\[[^']*\])'\), matrix\.group\)`)
)

// maxGroupMinutes is the most a host-lifecycle group ordinarily takes: its 45-minute limit
// less a runner 1.5 times slower than usual, and some room.
const maxGroupMinutes = 25

// EVERY host-lifecycle GROUP HAS ITS TIME BESIDE THE MATRIX, within what a slow runner still
// finishes, and every step names groups that exist: a scenario given a group the matrix lacks
// would never run, and nothing would say so.
func TestEveryHostLifecycleGroupHasItsTimeAndItsSteps(t *testing.T) {
	t.Parallel()

	source := readFile(t, filepath.Join("..", ".github", "workflows", "ci.yml"))

	var workflow struct {
		Jobs map[string]struct {
			Strategy struct {
				Matrix struct {
					Group []string `yaml:"group"`
				} `yaml:"matrix"`
			} `yaml:"strategy"`
			Steps []struct {
				Name string `yaml:"name"`
				If   string `yaml:"if"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(source), &workflow); err != nil {
		t.Fatal(err)
	}

	job := workflow.Jobs["host-lifecycle"]
	groups := job.Strategy.Matrix.Group

	if len(groups) == 0 {
		t.Fatal("the host-lifecycle job has no groups")
	}

	timed := map[string]int{}

	for _, row := range groupTimeRow.FindAllStringSubmatch(source, -1) {
		minutes, err := strconv.Atoi(row[2])
		if err != nil {
			t.Fatal(err)
		}

		if _, twice := timed[row[1]]; twice {
			t.Errorf("%s is in the table twice", row[1])
		}

		if !slices.Contains(groups, row[1]) {
			t.Errorf("the table times %s, which the matrix does not run", row[1])
		}

		if minutes > maxGroupMinutes {
			t.Errorf("%s ordinarily takes %d minutes, over %d: split it", row[1], minutes, maxGroupMinutes)
		}

		timed[row[1]] = minutes
	}

	selected := map[string]bool{}

	for _, step := range job.Steps {
		var names []string

		for _, m := range groupNamed.FindAllStringSubmatch(step.If, -1) {
			names = append(names, m[1])
		}

		for _, m := range groupList.FindAllStringSubmatch(step.If, -1) {
			var list []string
			if err := yaml.Unmarshal([]byte(m[1]), &list); err != nil {
				t.Fatalf("%s: %v", step.Name, err)
			}

			names = append(names, list...)
		}

		if strings.Contains(step.If, "matrix.group") && len(names) == 0 {
			t.Errorf("%s: its groups are not read from %q", step.Name, step.If)
		}

		for _, name := range names {
			if !slices.Contains(groups, name) {
				t.Errorf("%s runs in %s, which the matrix does not run", step.Name, name)
			}

			selected[name] = true
		}
	}

	for _, group := range groups {
		if _, ok := timed[group]; !ok {
			t.Errorf("%s has no time in the table beside the matrix", group)
		}

		if !selected[group] {
			t.Errorf("no step runs in %s", group)
		}
	}
}
