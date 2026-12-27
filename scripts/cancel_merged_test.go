package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type cancelWorkflow struct {
	On struct {
		PullRequest struct {
			Types []string `yaml:"types"`
		} `yaml:"pull_request"`
	} `yaml:"on"`
	Permissions map[string]string `yaml:"permissions"`
	Jobs        map[string]struct {
		If    string `yaml:"if"`
		Steps []struct {
			Run string            `yaml:"run"`
			Env map[string]string `yaml:"env"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func readCancelWorkflow(t *testing.T) cancelWorkflow {
	t.Helper()

	body, err := os.ReadFile("../.github/workflows/cancel-superseded.yml")
	if err != nil {
		t.Fatalf("read the workflow: %v", err)
	}

	var w cancelWorkflow
	if err := yaml.Unmarshal(body, &w); err != nil {
		t.Fatalf("parse the workflow: %v", err)
	}

	if len(w.Jobs["merged"].Steps) != 1 || len(w.Jobs["cancel"].Steps) != 1 {
		t.Fatal("the workflow's two jobs do not have one step each")
	}

	return w
}

// ONLY A MERGE WHERE CI RUNS ON THE PUSH cancels its own pull request's run: anywhere else
// that run is the only one the code gets. Text held to text, since only GitHub evaluates it.
func TestOnlyAMergeIntoATestedBranchCancelsItsOwnRun(t *testing.T) {
	t.Parallel()

	w := readCancelWorkflow(t)

	if !slices.Contains(w.On.PullRequest.Types, "closed") {
		t.Errorf("it runs on %q, never on a merge", w.On.PullRequest.Types)
	}

	const pr = "github.event.pull_request."

	if want := "github.event.action == 'closed' && " + pr + "merged == true && (" + pr + "base.ref == 'main' || startsWith(" +
		pr + "base.ref, 'release/')) && " + pr + "head.repo.full_name == github.repository"; w.Jobs["merged"].If != want {
		t.Errorf("a merge cancels its run if %q, want %q", w.Jobs["merged"].If, want)
	}

	if !strings.HasPrefix(w.Jobs["cancel"].If, "github.event.action != 'closed' && ") {
		t.Errorf("a close also cancels as a push does: %q", w.Jobs["cancel"].If)
	}

	if w.Permissions["pull-requests"] != "read" || w.Permissions["actions"] != "write" {
		t.Errorf("its token may %q", w.Permissions)
	}

	body, err := os.ReadFile("../.github/workflows/ci.yml")
	if err != nil {
		t.Fatalf("read ci.yml: %v", err)
	}

	var ci struct {
		On struct {
			Push struct {
				Branches []string `yaml:"branches"`
			} `yaml:"push"`
		} `yaml:"on"`
	}
	if err := yaml.Unmarshal(body, &ci); err != nil {
		t.Fatalf("parse ci.yml: %v", err)
	}

	if !slices.Equal(ci.On.Push.Branches, []string{"main", "release/**"}) {
		t.Errorf("CI runs on a push to %q, and a merge into main or release/ is taken to be tested by one", ci.On.Push.Branches)
	}
}

// fakeCancelGH answers the two lists from files through the caller's own --jq, refuses one
// whose file is absent, and records each cancel.
const fakeCancelGH = `#!/usr/bin/env bash
case "$*" in
"api --paginate -X GET repos/o/r/pulls -f state=open -f head=o:$BRANCH -f per_page=100 --jq "*) f=pulls ;;
"api --paginate repos/o/r/actions/workflows/ci.yml/runs?branch=$BRANCH&event=pull_request&per_page=100 --jq "*) f=runs ;;
"api --paginate -X GET repos/o/r/actions/workflows/ci.yml/runs -f branch=$BRANCH -f event=pull_request -f head_sha=abc -f per_page=100 --jq "*) f=runs ;;
"api -X POST repos/o/r/actions/runs/"*"/force-cancel")
	echo "$4" >>"$FAKE/cancelled"
	[ ! -f "$FAKE/finished" ]
	exit
	;;
*) echo "the fake gh was asked $*" >&2; exit 2 ;;
esac
[ -f "$FAKE/$f" ] || { echo "gh: HTTP 502" >&2; exit 1; }
jq -r "${!#}" "$FAKE/$f"
`

// runCancelScript runs one job's own script against the fake and answers what it cancelled.
func runCancelScript(t *testing.T, script, branch, pulls, runs string, finished bool) (string, []byte, error) {
	t.Helper()

	dir := t.TempDir()
	write := func(file, body string) {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", file, err)
		}
	}

	writeExecutable(t, filepath.Join(dir, "gh"), fakeCancelGH)

	if pulls != "" {
		write("pulls", pulls)
	}

	if runs != "" {
		write("runs", runs)
	}

	if finished {
		write("finished", "")
	}

	cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "FAKE="+dir, "REPO=o/r", "OWNER=o",
		"BRANCH="+branch, "HEAD_SHA=abc", "NUMBER=7", "EVENT=pull_request")

	out, runErr := cmd.CombinedOutput()

	got, err := os.ReadFile(filepath.Join(dir, "cancelled"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read what was cancelled: %v", err)
	}

	return string(got), out, runErr
}

// A RUN ON MAIN OR A RELEASE BRANCH IS NEVER CANCELLED, by a merge or by a push to a pull
// request, though GitHub's list held one that was not asked for.
func TestARunOfMainOrAReleaseBranchIsNeverCancelled(t *testing.T) {
	t.Parallel()

	w := readCancelWorkflow(t)

	for _, job := range []string{"merged", "cancel"} {
		for _, branch := range []string{"main", "release/v0.92", "topic"} {
			t.Run(job+" "+branch, func(t *testing.T) {
				t.Parallel()

				// At this commit and at another: one job looks for each.
				runs := `{"workflow_runs":[
{"id":1,"event":"push","status":"queued","head_sha":"abc","head_branch":"` + branch + `"},
{"id":2,"event":"push","status":"in_progress","head_sha":"def","head_branch":"` + branch + `"}]}`

				got, out, err := runCancelScript(t, w.Jobs[job].Steps[0].Run, branch, "[]", runs, false)
				if err != nil {
					t.Fatalf("it ended %v:\n%s", err, out)
				}

				if got != "" {
					t.Errorf("it cancelled %q, a push's run on %s:\n%s", got, branch, out)
				}
			})
		}
	}

	// A pull request FROM such a branch has runs that carry its name.
	for _, branch := range []string{"main", "release/v0.92"} {
		runs := `{"workflow_runs":[{"id":1,"event":"pull_request","status":"queued","head_sha":"abc","head_branch":"` + branch + `"}]}`

		got, out, err := runCancelScript(t, w.Jobs["merged"].Steps[0].Run, branch, "[]", runs, false)
		if err != nil || got != "" {
			t.Errorf("a merge from %s cancelled %q (%v):\n%s", branch, got, err, out)
		}
	}
}

// A PUSH TO A PULL REQUEST cancels its older commits' unfinished runs and no others.
func TestAPushCancelsItsPullRequestsOlderRuns(t *testing.T) {
	t.Parallel()

	got, out, err := runCancelScript(t, readCancelWorkflow(t).Jobs["cancel"].Steps[0].Run, "topic", "", `{"workflow_runs":[
{"id":1,"event":"pull_request","status":"queued","head_sha":"abc","head_branch":"topic"},
{"id":2,"event":"pull_request","status":"queued","head_sha":"def","head_branch":"topic"},
{"id":3,"event":"pull_request","status":"completed","head_sha":"def","head_branch":"topic"}]}`, false)
	if err != nil {
		t.Fatalf("it ended %v:\n%s", err, out)
	}

	if want := "repos/o/r/actions/runs/2/force-cancel\n"; got != want {
		t.Errorf("it cancelled %q, want %q:\n%s", got, want, out)
	}
}

func TestAMergedPullRequestsRunIsCancelled(t *testing.T) {
	t.Parallel()

	const (
		mine  = `{"number":7,"head":{"sha":"abc"}}`
		other = `{"number":8,"head":{"sha":"abc"}}`
		moved = `{"number":9,"head":{"sha":"def"}}`
		runs  = `{"workflow_runs":[
{"id":1,"event":"pull_request","status":"queued","head_sha":"abc","head_branch":"topic"},
{"id":2,"event":"pull_request","status":"in_progress","head_sha":"abc","head_branch":"topic"},
{"id":3,"event":"pull_request","status":"completed","head_sha":"abc","head_branch":"topic"},
{"id":4,"event":"pull_request","status":"queued","head_sha":"def","head_branch":"topic"},
{"id":5,"event":"pull_request","status":"queued","head_sha":"abc","head_branch":"another"}]}`
		both = "repos/o/r/actions/runs/1/force-cancel\nrepos/o/r/actions/runs/2/force-cancel\n"
	)

	script := readCancelWorkflow(t).Jobs["merged"].Steps[0].Run

	for name, tc := range map[string]struct {
		pulls, runs string
		finished    bool
		want        string
		fails       bool
	}{
		"its unfinished runs alone":            {pulls: "[]", runs: runs, want: both},
		"a list that still shows it open":      {pulls: "[" + mine + "]", runs: runs, want: both},
		"another open one at another commit":   {pulls: "[" + moved + "]", runs: runs, want: both},
		"another open one at the same commit":  {pulls: "[" + mine + "," + other + "]", runs: runs},
		"a run that finished in the meantime":  {pulls: "[]", runs: runs, finished: true, want: both},
		"no run":                               {pulls: "[]", runs: `{"workflow_runs":[]}`},
		"pull requests that could not be read": {runs: runs, fails: true},
		"runs that could not be read":          {pulls: "[]", fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, out, err := runCancelScript(t, script, "topic", tc.pulls, tc.runs, tc.finished)
			if (err != nil) != tc.fails {
				t.Fatalf("it ended %v, want a failure %v:\n%s", err, tc.fails, out)
			}

			if got != tc.want {
				t.Errorf("it cancelled %q, want %q:\n%s", got, tc.want, out)
			}
		})
	}
}
