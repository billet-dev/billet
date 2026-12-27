package scripts_test

import (
	"encoding/json"
	"maps"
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

	if len(w.Jobs) != 2 || len(w.Jobs["merged"].Steps) != 1 || len(w.Jobs["cancel"].Steps) != 1 {
		t.Fatal("the workflow is not its two jobs of one step each")
	}

	return w
}

// ONLY A MERGE WHERE CI RUNS ON THE PUSH cancels its own pull request's run: anywhere else
// that run is the only one the code gets. Text held to text, since only GitHub evaluates it.
func TestOnlyAMergeIntoATestedBranchCancelsItsOwnRun(t *testing.T) {
	t.Parallel()

	w := readCancelWorkflow(t)

	if want := []string{"opened", "synchronize", "reopened", "closed"}; !slices.Equal(w.On.PullRequest.Types, want) {
		t.Errorf("it runs on %q, want %q", w.On.PullRequest.Types, want)
	}

	const pr = "github.event.pull_request."

	if want := "github.event.action == 'closed' && " + pr + "merged == true && (" + pr + "base.ref == 'main' || startsWith(" +
		pr + "base.ref, 'release/')) && " + pr + "head.repo.full_name == github.repository"; w.Jobs["merged"].If != want {
		t.Errorf("a merge cancels its run if %q, want %q", w.Jobs["merged"].If, want)
	}

	if want := "github.event.action != 'closed' && " + pr + "head.repo.full_name == github.repository"; w.Jobs["cancel"].If != want {
		t.Errorf("a push cancels older runs if %q, want %q", w.Jobs["cancel"].If, want)
	}

	env := map[string]string{
		"GH_TOKEN": "${{ github.token }}",
		"REPO":     "${{ github.repository }}",
		"BRANCH":   "${{ " + pr + "head.ref }}",
		"HEAD_SHA": "${{ " + pr + "head.sha }}",
		"NUMBER":   "${{ " + pr + "number }}",
	}
	if got := w.Jobs["cancel"].Steps[0].Env; !maps.Equal(got, env) {
		t.Errorf("the push's script is given %q, want %q", got, env)
	}

	env["OWNER"] = "${{ github.repository_owner }}"
	if got := w.Jobs["merged"].Steps[0].Env; !maps.Equal(got, env) {
		t.Errorf("the merge's script is given %q, want %q", got, env)
	}

	if want := map[string]string{"actions": "write", "pull-requests": "read"}; !maps.Equal(w.Permissions, want) {
		t.Errorf("its token may %q, want %q", w.Permissions, want)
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
// whose file is absent, and records each cancel. It takes the branch only as a field of its
// own, which gh encodes.
const fakeCancelGH = `#!/usr/bin/env bash
case "$*" in
"api --paginate -X GET repos/o/r/pulls -f state=open -f head=o:$BRANCH -f per_page=100 --jq "*) f=pulls ;;
"api --paginate -X GET repos/o/r/actions/workflows/ci.yml/runs -f branch=$BRANCH -f event=pull_request -f per_page=100 --jq "*) f=runs ;;
"api --paginate -X GET repos/o/r/actions/workflows/ci.yml/runs -f branch=$BRANCH -f event=pull_request -f head_sha=abc -f per_page=100 --jq "*) f=runs ;;
"api -X POST repos/o/r/actions/runs/"*"/force-cancel")
	id=${4%/force-cancel}
	echo "${id##*/}" >>"$FAKE/cancelled"
	[ ! -f "$FAKE/refused" ]
	exit
	;;
"api repos/o/r/actions/runs/"*" --jq .status") grep -v unread "$FAKE/refused"; exit ;;
"api repos/o/r/pulls/7 --jq .head.sha")
	[ -f "$FAKE/runs-read" ] || { echo "the head was read before the runs" >&2; exit 2; }
	grep -v unread "$FAKE/head"
	exit
	;;
*) echo "the fake gh was asked $*" >&2; exit 2 ;;
esac
[ -f "$FAKE/$f" ] || { echo "gh: HTTP 502" >&2; exit 1; }
touch "$FAKE/$f-read"
jq -r "${!#}" "$FAKE/$f"
`

// ciRun is one run as GitHub lists it: by default an unfinished run of this pull request.
type ciRun struct {
	id                        int
	event, status, sha, owner string
}

func listRuns(t *testing.T, branch string, runs ...ciRun) string {
	t.Helper()

	or := func(value, otherwise string) string {
		if value == "" {
			return otherwise
		}

		return value
	}

	listed := []map[string]any{}
	for _, r := range runs {
		listed = append(listed, map[string]any{
			"id": r.id, "event": or(r.event, "pull_request"), "status": or(r.status, "queued"),
			"head_sha": or(r.sha, "abc"), "head_branch": branch,
			"head_repository": map[string]any{"full_name": or(r.owner, "o") + "/r"},
		})
	}

	body, err := json.Marshal(map[string]any{"workflow_runs": listed})
	if err != nil {
		t.Fatalf("write the runs: %v", err)
	}

	return string(body)
}

// cancelCase is one run of a job's own script against the fake. An empty list is one that
// cannot be read, refused is the status of a run whose cancel GitHub refuses, and head the
// pull request's commit now where it is not this one. Either is "unread" where asking fails.
type cancelCase struct {
	branch, pulls, runs, refused, head string
}

func (c cancelCase) run(t *testing.T, job string) (string, []byte, error) {
	t.Helper()

	dir := t.TempDir()

	if c.head == "" {
		c.head = "abc"
	}

	for file, body := range map[string]string{"pulls": c.pulls, "runs": c.runs, "refused": c.refused, "head": c.head} {
		if body == "" {
			continue
		}

		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", file, err)
		}
	}

	writeExecutable(t, filepath.Join(dir, "gh"), fakeCancelGH)

	cmd := exec.CommandContext(t.Context(), "bash", "-c", readCancelWorkflow(t).Jobs[job].Steps[0].Run)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "FAKE="+dir, "REPO=o/r", "OWNER=o",
		"BRANCH="+c.branch, "HEAD_SHA=abc", "NUMBER=7")

	out, runErr := cmd.CombinedOutput()

	got, err := os.ReadFile(filepath.Join(dir, "cancelled"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read what was cancelled: %v", err)
	}

	return strings.Join(strings.Fields(string(got)), " "), out, runErr
}

// A RUN ON MAIN OR A RELEASE BRANCH IS NEVER CANCELLED, whichever event started it, by a
// merge or by a push to a pull request, though GitHub's list held one not asked for.
func TestARunOfMainOrAReleaseBranchIsNeverCancelled(t *testing.T) {
	t.Parallel()

	for _, job := range []string{"merged", "cancel"} {
		for _, branch := range []string{"main", "release/v0.92", "topic"} {
			t.Run(job+" "+branch, func(t *testing.T) {
				t.Parallel()

				// At this commit and at another: one job looks for each.
				runs := []ciRun{{id: 1, event: "push"}, {id: 2, event: "push", sha: "def"}}
				if branch != "topic" {
					runs = append(runs, ciRun{id: 3}, ciRun{id: 4, sha: "def"})
				}

				got, out, err := cancelCase{branch: branch, pulls: "[]", runs: listRuns(t, branch, runs...)}.run(t, job)
				if err != nil {
					t.Fatalf("it ended %v:\n%s", err, out)
				}

				if got != "" {
					t.Errorf("it cancelled %q on %s:\n%s", got, branch, out)
				}
			})
		}
	}
}

// A BRANCH'S NAME CHOOSES NOTHING, whatever it spells.
func TestABranchsNameCannotChooseTheRunToCancel(t *testing.T) {
	t.Parallel()

	for _, branch := range []string{`x"or(1==1))|12345#`, `a#b`, `a&b`, `a+b`, `a%20b`, `a"b`, `a'b`, `$(echo${IFS}x)`} {
		t.Run(branch, func(t *testing.T) {
			t.Parallel()

			c := cancelCase{branch: branch, pulls: "[]", runs: listRuns(t, branch, ciRun{id: 1}, ciRun{id: 2, sha: "def"})}

			for job, want := range map[string]string{"merged": "1", "cancel": "2"} {
				got, out, err := c.run(t, job)
				if err != nil || got != want {
					t.Errorf("%s cancelled %q (%v), want %q:\n%s", job, got, err, want, out)
				}
			}
		})
	}
}

func TestEachJobCancelsItsOwnRunsAlone(t *testing.T) {
	t.Parallel()

	const (
		mine  = `{"number":7,"head":{"sha":"abc"}}`
		other = `{"number":8,"head":{"sha":"abc"}}`
		moved = `{"number":9,"head":{"sha":"def"}}`
	)

	all := listRuns(t, "topic", ciRun{id: 1}, ciRun{id: 2, status: "in_progress"}, ciRun{id: 3, status: "completed"},
		ciRun{id: 4, sha: "def"}, ciRun{id: 5, sha: "def", status: "completed"},
		ciRun{id: 6, owner: "fork"}, ciRun{id: 7, owner: "fork", sha: "def"})
	another := listRuns(t, "another", ciRun{id: 1}, ciRun{id: 2, sha: "def"})

	for name, tc := range map[string]struct {
		job   string
		c     cancelCase
		want  string
		fails bool
	}{
		"a merge: its unfinished runs":           {job: "merged", c: cancelCase{pulls: "[]", runs: all}, want: "1 2"},
		"a merge: a list still showing it open":  {job: "merged", c: cancelCase{pulls: "[" + mine + "]", runs: all}, want: "1 2"},
		"a merge: another open, another commit":  {job: "merged", c: cancelCase{pulls: "[" + moved + "]", runs: all}, want: "1 2"},
		"a merge: another open, the same commit": {job: "merged", c: cancelCase{pulls: "[" + mine + "," + other + "]", runs: all}},
		"a merge: another branch's runs":         {job: "merged", c: cancelCase{pulls: "[]", runs: another}},
		"a merge: no run":                        {job: "merged", c: cancelCase{pulls: "[]", runs: listRuns(t, "topic")}},
		"a merge: a run that finished since":     {job: "merged", c: cancelCase{pulls: "[]", runs: all, refused: "completed"}, want: "1 2"},
		"a merge: a cancel refused":              {job: "merged", c: cancelCase{pulls: "[]", runs: all, refused: "queued"}, want: "1 2", fails: true},
		"a merge: a refusal nothing explains":    {job: "merged", c: cancelCase{pulls: "[]", runs: all, refused: "unread"}, want: "1 2", fails: true},
		"a push: a newer push since":             {job: "cancel", c: cancelCase{runs: all, head: "def"}},
		"a push: its head not read":              {job: "cancel", c: cancelCase{runs: all, head: "unread"}, fails: true},
		"a merge: pull requests not read":        {job: "merged", c: cancelCase{runs: all}, fails: true},
		"a merge: runs not read":                 {job: "merged", c: cancelCase{pulls: "[]"}, fails: true},
		"a push: its older unfinished runs":      {job: "cancel", c: cancelCase{runs: all}, want: "4"},
		"a push: another branch's runs":          {job: "cancel", c: cancelCase{runs: another}},
		"a push: a run that finished since":      {job: "cancel", c: cancelCase{runs: all, refused: "completed"}, want: "4"},
		"a push: a cancel refused":               {job: "cancel", c: cancelCase{runs: all, refused: "queued"}, want: "4", fails: true},
		"a push: runs not read":                  {job: "cancel", c: cancelCase{}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tc.c.branch = "topic"

			got, out, err := tc.c.run(t, tc.job)
			if (err != nil) != tc.fails || got != tc.want {
				t.Errorf("it cancelled %q and ended %v, want %q and a failure %v:\n%s", got, err, tc.want, tc.fails, out)
			}
		})
	}
}
