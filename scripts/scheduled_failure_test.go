package scripts_test

import (
	"errors"
	"maps"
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

// THE SCRIPT IS HANDED THE WATCHED RUN, NOT ITS OWN, and only a run nobody was watching:
// github.run_attempt or github.workflow in place of the event's would read another run's
// jobs, or keep one issue for every workflow. Text held to text, since only GitHub
// evaluates it.
func TestTheScheduledFailureWorkflowReportsTheRunItWatched(t *testing.T) {
	t.Parallel()

	body, err := os.ReadFile("../.github/workflows/scheduled-failure.yml")
	if err != nil {
		t.Fatalf("read the workflow: %v", err)
	}

	var w struct {
		On struct {
			WorkflowRun struct {
				Types []string `yaml:"types"`
			} `yaml:"workflow_run"`
		} `yaml:"on"`
		Jobs map[string]struct {
			If    string `yaml:"if"`
			Steps []struct {
				Run string            `yaml:"run"`
				Env map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(body, &w); err != nil {
		t.Fatalf("parse the workflow: %v", err)
	}

	if !slices.Equal(w.On.WorkflowRun.Types, []string{"completed"}) {
		t.Errorf("it runs when a run is %q, want completed", w.On.WorkflowRun.Types)
	}

	const run = "github.event.workflow_run."

	job := w.Jobs["report"]
	if want := "(" + run + "event == 'schedule' || " + run + "event == 'push') && " + run + "head_branch == 'main' && " +
		run + "head_repository.full_name == github.repository"; job.If != want {
		t.Errorf("it reports a run if %q, want %q", job.If, want)
	}

	if len(job.Steps) == 0 {
		t.Fatal("the job has no steps")
	}

	last := job.Steps[len(job.Steps)-1]
	if last.Run != "scripts/scheduled-failure.sh" {
		t.Errorf("its last step runs %q", last.Run)
	}

	want := map[string]string{
		"GH_TOKEN": "${{ github.token }}", "REPOSITORY": "${{ github.repository }}",
		"WORKFLOW": "${{ " + run + "name }}", "CONCLUSION": "${{ " + run + "conclusion }}",
		"WORKFLOW_ID": "${{ " + run + "workflow_id }}",
		"RUN_ID":      "${{ " + run + "id }}", "RUN_ATTEMPT": "${{ " + run + "run_attempt }}",
		"RUN_URL": "${{ " + run + "html_url }}", "HEAD_SHA": "${{ " + run + "head_sha }}",
	}
	if !maps.Equal(last.Env, want) {
		t.Errorf("it hands the script %q, want %q", last.Env, want)
	}
}

// fakeIssuesGH answers the questions the script asks from files, and fails each of them, and
// each write, twice before it does where $FAKE/flaky says so, refuses one whose
// file is absent as gh does (exit 1, and a body on stdout only where GitHub sent one), and
// records every write as one line a call, its arguments each between brackets.
const fakeIssuesGH = `#!/usr/bin/env bash
case "$1 $3" in
"api repos/o/r/issues?state=open&per_page=100") f=issues ;;
"api repos/o/r/actions/workflows/5/runs?branch=main&status=completed&per_page=100") f=runs ;;
"api repos/o/r/actions/runs/77/jobs?per_page=100") f=jobs ;;
"api repos/o/r/actions/runs/81/jobs?per_page=100") f=jobs-81 ;;
"api repos/o/r/actions/runs/80/jobs?per_page=100") f=jobs-80 ;;
"api repos/o/r/actions/runs/77/attempts/2/jobs?per_page=100") f=jobs ;;
"issue "*)
	line=""
	for a in "$@"; do line="$line[$a]"; done
	printf '%s\n' "${line//$'\n'/ | }" >>"$FAKE/writes"
	[ ! -f "$FAKE/write-fails" ] && { [ ! -f "$FAKE/flaky" ] || [ "$(wc -l <"$FAKE/writes")" -ge 3 ]; }
	exit
	;;
*) echo "the fake gh was asked $*" >&2; exit 2 ;;
esac
[ "$2" = --paginate ] || { echo "asked without --paginate" >&2; exit 2; }
echo "$f" >>"$FAKE/asked"
if [ ! -f "$FAKE/$f" ] || { [ -f "$FAKE/flaky" ] && [ "$(grep -c "^$f\$" "$FAKE/asked")" -lt 3 ]; }; then
	# A connection that failed writes no body, and one GitHub refused writes one.
	[ -f "$FAKE/silent" ] || echo '{"message":"Server Error"}'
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
			`{"name":"Fine","conclusion":"success"},{"name":"The one","conclusion":"failure"},` +
			`{"name":"Its wait","conclusion":"cancelled"}]}]}` +
			// A second page, as --paginate writes it: a second document.
			`{"jobs":[{"name":"late","conclusion":"timed_out","steps":[]},{"name":"lost","conclusion":null}]}`
		run = "[This run](https://example.invalid/77)"
		// This run, an older one, and three newer that answer nothing: one a person
		// dispatched, one GitHub cancelled before it had a job, and one skipped.
		runs = `{"workflow_runs":[{"id":80,"event":"schedule","conclusion":"cancelled"},` +
			`{"id":79,"event":"push","conclusion":"skipped"},{"id":78,"event":"workflow_dispatch","conclusion":"success"},` +
			`{"id":77,"run_attempt":2,"event":"schedule","conclusion":"failure"}]}{"workflow_runs":[{"id":76,"event":"schedule","conclusion":"success"}]}`
		none = "none"
	)

	for _, tc := range []struct {
		name         string
		conclusion   string
		issues, jobs string // empty: GitHub does not answer
		runs         string // empty: runs, above; none: GitHub does not answer
		flaky        bool   // GitHub answers each question the third time
		silent       bool   // what does not answer says nothing on stdout
		writeFails   bool
		writes       []string // the start of each write, in order
		says         []string // what the only write says
		fails        bool
	}{
		{
			name: "a first failure opens one", conclusion: "failure", issues: others, jobs: jobs,
			writes: []string{"[issue][create][--repo][o/r][--title][" + title + "][--label][bug][--body]["},
			says: []string{
				run + " ended **failure**, at `012345678`.",
				// Those two alone: a job that passed or was skipped is not listed.
				"at `012345678`. |  | - **lane (ec2)** (failure): The one; Its wait | - **late** (timed_out) | " +
					"- **lost** (not finished) |  | A comment",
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
			name: "a cancelled run is a failure", conclusion: "cancelled", issues: `[]`,
			jobs:   `{"jobs":[{"name":"lane","conclusion":"cancelled"}]}`,
			writes: []string{"[issue][create]"},
			says:   []string{"ended **cancelled**", "- **lane** (cancelled) | "},
		},
		{
			name: "a run cancelled before it had a job says nothing", conclusion: "cancelled",
			issues: ours, jobs: `{"jobs":[]}`,
		},
		{
			name: "a run that failed before it had a job is a failure", conclusion: "startup_failure",
			issues: `[]`, jobs: `{"jobs":[]}`,
			writes: []string{"[issue][create]"},
			says:   []string{"ended **startup_failure**", "the run ended before one could"},
		},
		{
			name: "an older run that passes closes nothing", conclusion: "success", issues: ours, jobs: jobs,
			runs: `{"workflow_runs":[{"id":78,"event":"schedule","conclusion":"timed_out"}]}`,
		},
		{
			name: "an older run that fails opens nothing", conclusion: "failure", issues: `[]`, jobs: jobs,
			runs: `{"workflow_runs":[{"id":78,"event":"push","conclusion":"success"}]}`,
		},
		{
			name: "an earlier attempt that passes closes nothing", conclusion: "success", issues: ours, jobs: jobs,
			runs: `{"workflow_runs":[{"id":77,"run_attempt":3,"event":"schedule","conclusion":"failure"}]}`,
		},
		{
			// 81 had jobs when it was cancelled, so it is an answer.
			name: "a newer run cancelled at work is an answer", conclusion: "success", issues: ours, jobs: jobs,
			runs: `{"workflow_runs":[{"id":80,"event":"schedule","conclusion":"cancelled"},` +
				`{"id":81,"event":"schedule","conclusion":"cancelled"}]}`,
		},
		{
			name: "a run that may not be the newest closes nothing", conclusion: "success", issues: ours, jobs: jobs,
			runs: none, fails: true,
		},
		{
			// 82's jobs are not answered for.
			name: "a cancelled run that cannot be read closes nothing", conclusion: "success", issues: ours, jobs: jobs,
			runs: `{"workflow_runs":[{"id":82,"event":"schedule","conclusion":"cancelled"}]}`, fails: true,
		},
		{
			name: "a failure that may not be the newest is reported", conclusion: "failure", issues: ours, jobs: jobs,
			runs: none, writes: []string{"[issue][comment][9]"}, says: []string{"The one"},
		},
		{
			name: "jobs that are not what GitHub answers are still reported", conclusion: "failure", issues: `[]`,
			jobs: `{"jobs":7}`, writes: []string{"[issue][create]"}, says: []string{"Its jobs could not be read."},
		},
		{
			name: "GitHub is asked again", conclusion: "failure", issues: ours, jobs: jobs, flaky: true,
			writes: slices.Repeat([]string{"[issue][comment][9]"}, 3), says: []string{"The one"},
		},
		{
			name: "a failure whose jobs cannot be read is still reported", conclusion: "failure", issues: `[]`,
			writes: []string{"[issue][create]"},
			says:   []string{"Its jobs could not be read."},
		},
		{
			name: "a success closes every one of ours", conclusion: "success",
			issues: ours + `[{"number":3,"title":"` + title + `",` + bot + `}]`,
			writes: []string{
				"[issue][close][3][--repo][o/r][--comment][" + run + " passed, at `012345678`.]",
				"[issue][close][9][--repo][o/r][--comment][" + run + " passed, at `012345678`.]",
			},
		},
		{name: "a success with none open writes nothing", conclusion: "success", issues: others},
		{name: "a skipped run says nothing", conclusion: "skipped", issues: ours},
		{name: "a neutral run says nothing", conclusion: "neutral", issues: ours},
		{name: "issues GitHub refuses open no second one", conclusion: "failure", jobs: jobs, fails: true},
		{name: "issues nothing answers for open no second one", conclusion: "failure", jobs: jobs, silent: true, fails: true},
		{
			name: "an issue that cannot be written fails the run", conclusion: "failure", issues: `[]`, jobs: jobs,
			writeFails: true, writes: slices.Repeat([]string{"[issue][create]"}, 3), fails: true,
		},
		{
			name: "a comment that cannot be written fails the run", conclusion: "failure", issues: ours, jobs: jobs,
			writeFails: true, writes: slices.Repeat([]string{"[issue][comment][9]"}, 3), fails: true,
		},
		{
			name: "an issue that cannot be closed fails the run", conclusion: "success", issues: ours,
			writeFails: true, writes: slices.Repeat([]string{"[issue][close][9]"}, 3), fails: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := t.TempDir()
			writeExecutable(t, filepath.Join(fake, "gh"), fakeIssuesGH)

			if tc.runs == "" {
				tc.runs = runs
			}

			for name, body := range map[string]string{
				"issues": tc.issues, "jobs": tc.jobs, "runs": tc.runs,
				"jobs-80": `{"jobs":[]}`, "jobs-81": `{"jobs":[{"name":"lane","conclusion":"cancelled"}]}`,
			} {
				if body == "" || body == none {
					continue
				}

				if err := os.WriteFile(filepath.Join(fake, name), []byte(body), 0o600); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
			}

			for name, set := range map[string]bool{"write-fails": tc.writeFails, "silent": tc.silent, "flaky": tc.flaky} {
				if !set {
					continue
				}

				if err := os.WriteFile(filepath.Join(fake, name), nil, 0o600); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
			}

			cmd := exec.CommandContext(t.Context(), "bash", "scheduled-failure.sh")
			cmd.Env = []string{
				"PATH=" + fake + ":" + os.Getenv("PATH"), "FAKE=" + fake,
				"REPOSITORY=o/r", "WORKFLOW=Fuzz", "WORKFLOW_ID=5", "RETRY_SECONDS=0", "CONCLUSION=" + tc.conclusion, "RUN_ID=77", "RUN_ATTEMPT=2",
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
