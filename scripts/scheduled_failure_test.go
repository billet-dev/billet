package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// EVERY WORKFLOW WITH A SCHEDULE IS WATCHED, and nothing else is: a scheduled run fails
// on a page nobody opens (#2550), and a name GitHub does not know is watched silently.
func TestEveryScheduledWorkflowIsWatched(t *testing.T) {
	t.Parallel()

	type triggers struct {
		Schedule    []map[string]string `yaml:"schedule"`
		WorkflowRun struct {
			Workflows []string `yaml:"workflows"`
		} `yaml:"workflow_run"`
	}

	paths, err := filepath.Glob("../.github/workflows/*.y*ml")
	if err != nil {
		t.Fatalf("list the workflows: %v", err)
	}

	var scheduled, watched []string

	for _, path := range paths {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}

		var w struct {
			Name string    `yaml:"name"`
			On   yaml.Node `yaml:"on"`
		}
		if err := yaml.Unmarshal(body, &w); err != nil {
			t.Fatalf("%s: %v", path, err)
		}

		// `on: push` and `on: [push]` can hold no schedule.
		var on triggers
		if w.On.Kind == yaml.MappingNode {
			if err := w.On.Decode(&on); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
		}

		if len(on.Schedule) > 0 {
			scheduled = append(scheduled, w.Name)
		}

		if filepath.Base(path) == "scheduled-failure.yml" {
			watched = on.WorkflowRun.Workflows
		}
	}

	slices.Sort(scheduled)
	slices.Sort(watched)

	if len(scheduled) == 0 || !slices.Equal(scheduled, watched) {
		t.Fatalf("scheduled-failure.yml watches %q, and the workflows with a schedule are %q", watched, scheduled)
	}
}

// fakeIssuesGH answers the two questions the script asks from files, refuses one whose
// file is absent as gh does (a body on stdout, a message on stderr, exit 1), and records
// every write as one line a call, its arguments each between brackets.
const fakeIssuesGH = `#!/usr/bin/env bash
case "$1 $3" in
"api repos/o/r/issues?state=open&per_page=100") f=issues ;;
"api repos/o/r/actions/runs/77/attempts/2/jobs?per_page=100") f=jobs ;;
"issue "*)
	line=""
	for a in "$@"; do line="$line[$a]"; done
	printf '%s\n' "${line//$'\n'/ | }" >>"$FAKE/writes"
	[ ! -f "$FAKE/write-fails" ]
	exit
	;;
*) echo "the fake gh was asked $*" >&2; exit 2 ;;
esac
[ "$2" = --paginate ] || { echo "asked without --paginate" >&2; exit 2; }
if [ ! -f "$FAKE/$f" ]; then
	echo '{"message":"Server Error"}'
	echo "gh: HTTP 502" >&2
	exit 1
fi
cat "$FAKE/$f"
`

func TestAScheduledFailureKeepsOneIssue(t *testing.T) {
	t.Parallel()

	const (
		title  = "Scheduled: Fuzz is failing"
		bot    = `"user":{"login":"github-actions[bot]"}`
		person = `"user":{"login":"someone"}`
		ours   = `[{"number":9,"title":"` + title + `",` + bot + `}]`
		// A person's issue of that title, a pull request of it, and another workflow's.
		others = `[{"number":4,"title":"` + title + `",` + person + `},` +
			`{"number":5,"title":"` + title + `",` + bot + `,"pull_request":{}},` +
			`{"number":6,"title":"Scheduled: Guest image is failing",` + bot + `}]`
		jobs = `{"jobs":[{"name":"good","conclusion":"success","steps":[]},` +
			`{"name":"unused","conclusion":"skipped"},` +
			`{"name":"lane (ec2)","conclusion":"failure","steps":[` +
			`{"name":"Fine","conclusion":"success"},{"name":"The one","conclusion":"failure"}]}]}` +
			// A second page, as --paginate writes it: a second document.
			`{"jobs":[{"name":"late","conclusion":"timed_out","steps":[]}]}`
		run = "[This run](https://example.invalid/77)"
	)

	for _, tc := range []struct {
		name         string
		conclusion   string
		issues, jobs string // empty: GitHub does not answer
		writeFails   bool
		writes       []string // the start of each write, in order
		says         []string // what the only write says
		fails        bool
	}{
		{
			name: "a first failure opens one", conclusion: "failure", issues: others, jobs: jobs,
			writes: []string{"[issue][create][--repo][o/r][--title][" + title + "]"},
			says: []string{
				run + " ended **failure**, at `012345678`.",
				// Those two alone: a job that passed or was skipped is not listed.
				"at `012345678`. |  | - **lane (ec2)** (failure): The one | - **late** (timed_out) |  | A comment",
			},
		},
		{
			name: "another comments on it", conclusion: "timed_out", issues: ours, jobs: jobs,
			writes: []string{"[issue][comment][9][--repo][o/r]"},
			says:   []string{"ended **timed_out**", "The one"},
		},
		{
			// On two pages, and the older stands.
			name: "the oldest of two is updated", conclusion: "failure", jobs: jobs,
			issues: ours + `[{"number":3,"title":"` + title + `",` + bot + `}]`,
			writes: []string{"[issue][comment][3]"},
		},
		{
			name: "a cancelled run is a failure", conclusion: "cancelled", issues: `[]`, jobs: `{"jobs":[]}`,
			writes: []string{"[issue][create]"},
			says:   []string{"ended **cancelled**", "the run ended before one could"},
		},
		{
			name: "a failure whose jobs cannot be read is still reported", conclusion: "failure", issues: `[]`,
			writes: []string{"[issue][create]"},
			says:   []string{"Its jobs could not be read."},
		},
		{
			name: "a success closes every one of ours", conclusion: "success",
			issues: ours + `[{"number":3,"title":"` + title + `",` + bot + `}]`,
			writes: []string{"[issue][close][3]", "[issue][close][9]"},
		},
		{name: "a success with none open writes nothing", conclusion: "success", issues: others},
		{name: "a skipped run says nothing", conclusion: "skipped", issues: ours},
		{name: "issues that cannot be read open no second one", conclusion: "failure", jobs: jobs, fails: true},
		{
			name: "an issue that cannot be written fails the run", conclusion: "failure", issues: `[]`, jobs: jobs,
			writeFails: true, writes: []string{"[issue][create]"}, fails: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := t.TempDir()
			writeExecutable(t, filepath.Join(fake, "gh"), fakeIssuesGH)

			for name, body := range map[string]string{"issues": tc.issues, "jobs": tc.jobs} {
				if body == "" {
					continue
				}

				if err := os.WriteFile(filepath.Join(fake, name), []byte(body), 0o600); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
			}

			if tc.writeFails {
				if err := os.WriteFile(filepath.Join(fake, "write-fails"), nil, 0o600); err != nil {
					t.Fatalf("write write-fails: %v", err)
				}
			}

			cmd := exec.CommandContext(t.Context(), "bash", "scheduled-failure.sh")
			cmd.Env = []string{
				"PATH=" + fake + ":" + os.Getenv("PATH"), "FAKE=" + fake,
				"REPOSITORY=o/r", "WORKFLOW=Fuzz", "CONCLUSION=" + tc.conclusion, "RUN_ID=77", "RUN_ATTEMPT=2",
				"RUN_URL=https://example.invalid/77", "HEAD_SHA=0123456789abcdef0123456789abcdef01234567",
			}

			out, err := cmd.CombinedOutput()

			var exit *exec.ExitError
			if err != nil && !errors.As(err, &exit) {
				t.Fatalf("run the script: %v", err)
			}

			if (err != nil) != tc.fails {
				t.Fatalf("the script ended %v, want a failure: %t\n%s", err, tc.fails, out)
			}

			recorded, err := os.ReadFile(filepath.Join(fake, "writes"))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("read the writes: %v", err)
			}

			var writes []string
			if len(recorded) > 0 {
				writes = strings.Split(strings.TrimSuffix(string(recorded), "\n"), "\n")
			}

			if len(writes) != len(tc.writes) {
				t.Fatalf("it wrote %q, want %d writes\n%s", writes, len(tc.writes), out)
			}

			for i, want := range tc.writes {
				if !strings.HasPrefix(writes[i], want) {
					t.Errorf("write %d is %q, want it to begin %q", i, writes[i], want)
				}
			}

			for _, want := range tc.says {
				if !strings.Contains(writes[0], want) {
					t.Errorf("it wrote %q, which does not say %q", writes[0], want)
				}
			}
		})
	}
}
