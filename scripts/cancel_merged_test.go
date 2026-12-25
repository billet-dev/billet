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
"api --paginate -X GET repos/o/r/pulls -f state=open -f head=o:topic -f per_page=100 --jq "*) f=pulls ;;
"api --paginate -X GET repos/o/r/actions/workflows/ci.yml/runs -f branch=topic -f event=pull_request -f head_sha=abc -f per_page=100 --jq "*) f=runs ;;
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

func TestAMergedPullRequestsRunIsCancelled(t *testing.T) {
	t.Parallel()

	const (
		mine  = `{"number":7,"head":{"sha":"abc"}}`
		other = `{"number":8,"head":{"sha":"abc"}}`
		moved = `{"number":9,"head":{"sha":"def"}}`
		runs  = `{"workflow_runs":[
{"id":1,"status":"queued","head_sha":"abc","head_branch":"topic"},
{"id":2,"status":"in_progress","head_sha":"abc","head_branch":"topic"},
{"id":3,"status":"completed","head_sha":"abc","head_branch":"topic"},
{"id":4,"status":"queued","head_sha":"def","head_branch":"topic"},
{"id":5,"status":"queued","head_sha":"abc","head_branch":"another"}]}`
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

			dir := t.TempDir()
			write := func(file, body string, mode os.FileMode) {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(body), mode); err != nil {
					t.Fatalf("write %s: %v", file, err)
				}
			}

			write("gh", fakeCancelGH, 0o700)

			if tc.pulls != "" {
				write("pulls", tc.pulls, 0o600)
			}

			if tc.runs != "" {
				write("runs", tc.runs, 0o600)
			}

			if tc.finished {
				write("finished", "", 0o600)
			}

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "FAKE="+dir,
				"REPO=o/r", "OWNER=o", "BRANCH=topic", "HEAD_SHA=abc", "NUMBER=7")

			out, err := cmd.CombinedOutput()
			if (err != nil) != tc.fails {
				t.Fatalf("it ended %v, want a failure %v:\n%s", err, tc.fails, out)
			}

			got, err := os.ReadFile(filepath.Join(dir, "cancelled"))
			if err != nil && !os.IsNotExist(err) {
				t.Fatalf("read what was cancelled: %v", err)
			}

			if string(got) != tc.want {
				t.Errorf("it cancelled %q, want %q:\n%s", got, tc.want, out)
			}
		})
	}
}
