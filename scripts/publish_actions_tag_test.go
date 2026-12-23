package scripts_test

import (
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// actionsFixture is a release of billet's own actions, as cut-release.yml leaves
// one: each action calling the others at the release's tag, among files no job
// uses, with the release's tag and the moving major published to a remote.
type actionsFixture struct {
	repo, remote, release string
	// tools holds the stand-in gh, which runs the script's own jq over rules.
	tools string
}

// tagRule is the rule the script asks GitHub for, as GitHub answers it.
const tagRule = `{"id":7,"target":"tag","enforcement":"active","conditions":{"ref_name":{"include":["refs/tags/actions/v*.*.*"],"exclude":[]}},"rules":[{"type":"deletion"},{"type":"update"}]}`

// ruleTools is a gh that answers the repository's rules with rule, or fails.
func ruleTools(t *testing.T, rule string) string {
	t.Helper()

	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed")
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rule.json"), []byte(rule), 0o600); err != nil {
		t.Fatalf("write the rule: %v", err)
	}

	gh := `#!/bin/bash
set -euo pipefail
dir=$(dirname "$0")
url= jq=
while [ $# -gt 0 ]; do
	case $1 in
	--jq) jq=$2; shift ;;
	repos/*) url=$1 ;;
	esac
	shift
done
[ -s "$dir/rule.json" ] || { echo "HTTP 503" >&2; exit 1; }
case $url in
repos/acme/billet/rulesets) jq -s . "$dir/rule.json" | jq -r "$jq" ;;
repos/acme/billet/rulesets/7) jq -r "$jq" "$dir/rule.json" ;;
*) echo "HTTP 404 $url" >&2; exit 1 ;;
esac
`
	if err := forkSafeWriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatalf("write the stand-in gh: %v", err)
	}

	return dir
}

const actionsRelease = "v0.92.0"

// jobActions are the actions a job uses, which the small tag holds.
var jobActions = []string{"build-push-action", "setup-docker-builder", "stickydisk", "stop-docker-builder"}

func newActionsFixture(t *testing.T) actionsFixture {
	t.Helper()

	repo := newRepo(t)

	put := func(name string, body []byte, mode fs.FileMode) {
		t.Helper()

		full := filepath.Join(repo, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("create the directory of %s: %v", name, err)
		}

		if err := forkSafeWriteFile(full, body, mode); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	// THE TREE'S OWN ACTIONS, whichever ref they name now, at the release's.
	siblings := regexp.MustCompile(`(billet-dev/billet/actions/[a-z-]+)@(main|v[0-9.]+)`)

	for _, dir := range append([]string{"converge-fleet"}, jobActions...) {
		root := filepath.Join("..", "actions", dir)

		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}

			info, err := d.Info()
			if err != nil {
				return err
			}

			body, err := os.ReadFile(p)
			if err != nil {
				return err
			}

			if d.Name() == "action.yml" {
				body = siblings.ReplaceAll(body, []byte("${1}@"+actionsRelease))
			}

			rel, err := filepath.Rel("..", p)
			if err != nil {
				return err
			}

			put(filepath.ToSlash(rel), body, info.Mode().Perm())

			return nil
		})
		if err != nil {
			t.Fatalf("copy %s: %v", root, err)
		}
	}

	for _, name := range []string{"LICENSE", "NOTICE"} {
		body, err := os.ReadFile(filepath.Join("..", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}

		put(name, body, 0o644)
	}

	put("internal/large.go", []byte("package internal\n"), 0o644)
	put("actions/actions_test.go", []byte("package actions\n"), 0o644)
	fixtureGit(t, repo, "add", "-A")
	commit(t, repo, "Release "+actionsRelease)
	fixtureGit(t, repo, "tag", "-a", actionsRelease, "-m", actionsRelease)
	fixtureGit(t, repo, "tag", "-a", "v0", "-m", "v0 -> "+actionsRelease)

	remote := t.TempDir()
	fixtureGit(t, remote, "init", "--quiet", "--bare", "--template=")
	fixtureGit(t, repo, "remote", "add", "origin", remote)
	fixtureGit(t, repo, "push", "--quiet", "origin", "main", "refs/tags/"+actionsRelease, "refs/tags/v0")

	return actionsFixture{repo: repo, remote: remote, tools: ruleTools(t, tagRule),
		release: strings.TrimSpace(gitOutput(t, repo, "rev-parse", "HEAD"))}
}

// publish runs the script for a release, from the fixture's clone.
func (f actionsFixture) publish(t *testing.T, tag string, env ...string) (string, error) {
	t.Helper()

	script, err := filepath.Abs("publish-actions-tag.sh")
	if err != nil {
		t.Fatalf("absolute script path: %v", err)
	}

	cmd := exec.CommandContext(t.Context(), script)
	cmd.Dir = f.repo
	cmd.Env = append(append(fixtureGitEnv(), "RELEASE_TAG="+tag, "GITHUB_REPOSITORY=acme/billet",
		"PATH="+f.tools+string(os.PathListSeparator)+os.Getenv("PATH")), env...)
	out, err := cmd.CombinedOutput()

	return string(out), err
}

// at is the commit a remote's tag names, or nothing.
func (f actionsFixture) at(t *testing.T, tag string) string {
	t.Helper()

	return strings.TrimSpace(gitOutput(t, f.remote, "for-each-ref", "--format=%(objectname)", "refs/tags/"+tag))
}

// THE SMALL TAG HOLDS THE RELEASE'S OWN BYTES: the four actions, the license and
// the notice, every file and mode as the release has them, apart from the refs
// the actions call each other by, which name the small tag.
func TestTheActionsTagIsTheReleasesOwnActionsAndNothingElse(t *testing.T) {
	t.Parallel()

	f := newActionsFixture(t)

	if out, err := f.publish(t, actionsRelease); err != nil {
		t.Fatalf("publish: %v\n%s", err, out)
	}

	const small = "actions/" + actionsRelease

	list := func(dir, ref string, paths ...string) []string {
		return strings.Split(strings.TrimSpace(gitOutput(t, dir,
			append([]string{"ls-tree", "-r", "--format=%(objectmode) %(path)", ref, "--"}, paths...)...)), "\n")
	}

	want := []string{"LICENSE", "NOTICE"}
	for _, name := range jobActions {
		want = append(want, "actions/"+name)
	}

	got := list(f.remote, small)
	if release := list(f.repo, actionsRelease, want...); !slices.Equal(got, release) {
		t.Fatalf("the small tag holds\n%s\nwant the release's\n%s", strings.Join(got, "\n"), strings.Join(release, "\n"))
	}

	pins := 0

	for _, line := range got {
		_, name, _ := strings.Cut(line, " ")
		body := gitOutput(t, f.remote, "cat-file", "blob", small+":"+name)
		release := gitOutput(t, f.repo, "cat-file", "blob", actionsRelease+":"+name)

		if path.Base(name) == "action.yml" {
			pins += strings.Count(body, "@"+small+"\n")
			release = strings.ReplaceAll(release, "@"+actionsRelease+"\n", "@"+small+"\n")
		}

		if body != release {
			t.Errorf("%s is not the release's own:\n%s", name, body)
		}
	}

	if pins != 3 {
		t.Errorf("%d calls between the actions name the small tag, want 3", pins)
	}

	commit := gitOutput(t, f.remote, "cat-file", "commit", small)
	if strings.Contains(commit, "\nparent ") {
		t.Errorf("the small commit has a parent, which brings billet's history with it:\n%s", commit)
	}

	if !strings.Contains(commit, actionsRelease) || !strings.Contains(commit, f.release) {
		t.Errorf("the small commit names neither its release nor its source:\n%s", commit)
	}

	if f.at(t, "actions/v0") != f.at(t, small) {
		t.Errorf("actions/v0 names %q, want %q", f.at(t, "actions/v0"), f.at(t, small))
	}
}

// AN ACTION REACHES FOR NOTHING ITS TAG DOES NOT HOLD: no path climbs out of its
// own directory in what runs, and no page links to a file left behind.
func TestTheJobActionsReachForNothingOutsideTheirTag(t *testing.T) {
	t.Parallel()

	link := regexp.MustCompile(`\]\(([^)#]+)`)
	calls := regexp.MustCompile(`billet-dev/billet/([^@\s` + "`" + `]+)@`)
	read, called := 0, 0

	for _, name := range jobActions {
		root := filepath.Join("..", "actions", name)

		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}

			body, err := os.ReadFile(p)
			if err != nil {
				return err
			}

			read++

			for _, call := range calls.FindAllSubmatch(body, -1) {
				called++

				if !slices.Contains(jobActions, strings.TrimPrefix(string(call[1]), "actions/")) {
					t.Errorf("%s calls %s, which the small tag does not hold", p, call[1])
				}
			}

			if filepath.Ext(p) != ".md" {
				if bytes.Contains(body, []byte("../")) {
					t.Errorf("%s names a path outside its own directory", p)
				}

				return nil
			}

			for _, m := range link.FindAllSubmatch(body, -1) {
				target := string(m[1])
				if strings.Contains(target, "://") {
					continue
				}

				in := path.Join("actions", name, target)
				held := slices.ContainsFunc(jobActions, func(a string) bool {
					return strings.HasPrefix(in, "actions/"+a+"/")
				})

				if _, err := os.Stat(filepath.Join("..", filepath.FromSlash(in))); !held || err != nil {
					t.Errorf("%s links to %s, which the small tag does not hold", p, target)
				}
			}

			return nil
		})
		if err != nil {
			t.Fatalf("read %s: %v", root, err)
		}
	}

	if read == 0 || called < 3 {
		t.Fatalf("read %d files calling %d actions; the actions are no longer where this looks", read, called)
	}
}

// A SECOND RUN CHANGES NOTHING, from a clone that never saw the first one's
// commit; one whose release would make other content fails and moves nothing.
func TestAPublishedActionsTagNeverMoves(t *testing.T) {
	t.Parallel()

	f := newActionsFixture(t)

	if out, err := f.publish(t, actionsRelease); err != nil {
		t.Fatalf("publish: %v\n%s", err, out)
	}

	exact := f.at(t, "actions/"+actionsRelease)

	fresh := actionsFixture{repo: t.TempDir(), remote: f.remote, tools: f.tools}
	fixtureGit(t, fresh.repo, "clone", "--quiet", f.remote, ".")

	if out, err := fresh.publish(t, actionsRelease); err != nil {
		t.Fatalf("the second run failed: %v\n%s", err, out)
	}

	if got := f.at(t, "actions/"+actionsRelease); got != exact {
		t.Fatalf("a second run moved the tag from %s to %s", exact, got)
	}

	// THE TAG AT OTHER CONTENT, as a hand or a changed script would leave it.
	other := strings.TrimSpace(gitOutput(t, f.repo, "rev-parse", "HEAD"))
	fixtureGit(t, f.remote, "update-ref", "refs/tags/actions/"+actionsRelease, other)

	out, err := fresh.publish(t, actionsRelease)
	if err == nil || !strings.Contains(out, "it never moves") {
		t.Fatalf("a tag at other content was accepted: %v\n%s", err, out)
	}

	if got := f.at(t, "actions/"+actionsRelease); got != other {
		t.Errorf("the refused run moved the tag to %s", got)
	}

	if got := f.at(t, "actions/v0"); got != exact {
		t.Errorf("the refused run moved actions/v0 to %s", got)
	}
}

// THE MOVING TAG FOLLOWS v0: an old release's job run again publishes its own tag
// and takes nobody back.
func TestTheMovingActionsTagFollowsTheMajor(t *testing.T) {
	t.Parallel()

	f := newActionsFixture(t)

	siblings := filepath.Join(f.repo, "actions")
	for _, name := range []string{"build-push-action", "setup-docker-builder"} {
		p := filepath.Join(siblings, name, "action.yml")

		body, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}

		if err := os.WriteFile(p, bytes.ReplaceAll(body, []byte("@"+actionsRelease), []byte("@v0.93.0")), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	fixtureGit(t, f.repo, "add", "-A")
	commit(t, f.repo, "Release v0.93.0")
	fixtureGit(t, f.repo, "tag", "-a", "v0.93.0", "-m", "v0.93.0")
	fixtureGit(t, f.repo, "tag", "-f", "-a", "v0", "-m", "v0 -> v0.93.0")
	fixtureGit(t, f.repo, "push", "--quiet", "--force", "origin", "refs/tags/v0.93.0", "refs/tags/v0")

	for _, tag := range []string{"v0.93.0", actionsRelease} {
		if out, err := f.publish(t, tag); err != nil {
			t.Fatalf("publish %s: %v\n%s", tag, err, out)
		}
	}

	newest, older := f.at(t, "actions/v0.93.0"), f.at(t, "actions/"+actionsRelease)
	if newest == "" || older == "" || newest == older {
		t.Fatalf("the two releases' tags are %q and %q", newest, older)
	}

	if got := f.at(t, "actions/v0"); got != newest {
		t.Errorf("actions/v0 names %s, want v0's release %s", got, newest)
	}
}

// WHAT CANNOT BE PUBLISHED WHOLE PUBLISHES NOTHING.
func TestARefusedActionsTagPublishesNothing(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		tag, remote, says string
		rule              *string
		change            func(t *testing.T, f actionsFixture)
	}{
		"an action called at another ref": {tag: "v0.92.1", says: "at another ref than v0.92.1",
			change: func(t *testing.T, f actionsFixture) {
				t.Helper()
				commit(t, f.repo, "Release v0.92.1")
				fixtureGit(t, f.repo, "tag", "v0.92.1")
			}},
		"an action gone": {tag: "v0.92.1", says: "has no actions/stickydisk",
			change: func(t *testing.T, f actionsFixture) {
				t.Helper()
				fixtureGit(t, f.repo, "rm", "-rq", "actions/stickydisk")
				commit(t, f.repo, "Release v0.92.1")
				fixtureGit(t, f.repo, "tag", "v0.92.1")
			}},
		"a remote that does not answer": {tag: actionsRelease, remote: "/nowhere", says: "could not read the tags"},
		"rules that cannot be read":     {tag: actionsRelease, says: "could not read the tag rules", rule: new("")},
		"no rule in force": {tag: actionsRelease, says: "has no active rule",
			rule: new(strings.Replace(tagRule, `"active"`, `"disabled"`, 1))},
		"a rule on branches": {tag: actionsRelease, says: "has no active rule",
			rule: new(strings.Replace(tagRule, `"target":"tag"`, `"target":"branch"`, 1))},
		"a rule on other tags": {tag: actionsRelease, says: "has no active rule",
			rule: new(strings.Replace(tagRule, "refs/tags/actions/v*.*.*", "refs/tags/v*", 1))},
		"a rule with an exception": {tag: actionsRelease, says: "has no active rule",
			rule: new(strings.Replace(tagRule, `"exclude":[]`, `"exclude":["refs/tags/actions/v0.92.0"]`, 1))},
		"a rule that lets a tag move": {tag: actionsRelease, says: "has no active rule",
			rule: new(strings.Replace(tagRule, `"update"`, `"creation"`, 1))},
		"a rule that lets a tag go": {tag: actionsRelease, says: "has no active rule",
			rule: new(strings.Replace(tagRule, `"deletion"`, `"creation"`, 1))},
		"a tag that is no release": {tag: "v0.92", says: "is not a release version"},
		"a release not here":       {tag: "v0.94.0", says: "is not in this clone"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newActionsFixture(t)
			if c.rule != nil {
				f.tools = ruleTools(t, *c.rule)
			}

			if c.change != nil {
				c.change(t, f)
			}

			var env []string
			if c.remote != "" {
				env = append(env, "ACTIONS_REMOTE="+c.remote)
			}

			out, err := f.publish(t, c.tag, env...)
			if err == nil || !strings.Contains(out, c.says) {
				t.Errorf("err %v, want a refusal saying %q:\n%s", err, c.says, out)
			}

			if tags := gitOutput(t, f.remote, "tag", "--list", "actions/*"); tags != "" {
				t.Errorf("a refused run published %s", tags)
			}
		})
	}
}

// NOTHING THAT LOOKS FOR A RELEASE TAKES AN actions/v TAG FOR ONE: not the next
// version, not the release a tree is, and no workflow a pushed tag starts.
func TestAnActionsTagIsNeverTakenForARelease(t *testing.T) {
	t.Parallel()

	f := newActionsFixture(t)
	for _, tag := range []string{"actions/v0", "actions/v9.9.9"} {
		fixtureGit(t, f.repo, "tag", tag)
	}

	run := func(script string, env ...string) string {
		t.Helper()

		file, err := filepath.Abs(script)
		if err != nil {
			t.Fatalf("absolute path of %s: %v", script, err)
		}

		cmd := exec.CommandContext(t.Context(), file)
		cmd.Dir = f.repo
		cmd.Env = append(fixtureGitEnv(), env...)

		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", script, err, out)
		}

		return string(out)
	}

	plan := filepath.Join(t.TempDir(), "plan")
	run("plan-release.sh", "GITHUB_OUTPUT="+plan, "BILLET_CUT_PROTOCOL=preview-confirm")

	planned, err := os.ReadFile(plan)
	if err != nil {
		t.Fatalf("read the plan: %v", err)
	}

	if !strings.Contains(string(planned), "tag=v0.93.0\n") || !strings.Contains(string(planned), "previous="+actionsRelease+"\n") {
		t.Errorf("the next release was planned from an actions tag:\n%s", planned)
	}

	if got := run("release-ref.sh"); got != actionsRelease+"\n" {
		t.Errorf("the tree is said to be release %q, want %s", got, actionsRelease)
	}

	workflows, err := filepath.Glob(filepath.Join("..", ".github", "workflows", "*.yml"))
	if err != nil || len(workflows) == 0 {
		t.Fatalf("found %d workflows: %v", len(workflows), err)
	}

	filters := 0

	for _, p := range workflows {
		body, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}

		var doc struct {
			On yaml.Node `yaml:"on"`
		}
		if err := yaml.Unmarshal(body, &doc); err != nil {
			t.Fatalf("parse %s: %v", p, err)
		}

		var on struct {
			Push *struct {
				Tags     []string `yaml:"tags"`
				Branches []string `yaml:"branches"`
			} `yaml:"push"`
		}
		if doc.On.Kind != yaml.MappingNode {
			continue
		}

		if err := doc.On.Decode(&on); err != nil {
			t.Fatalf("read what starts %s: %v", p, err)
		}

		if on.Push == nil {
			continue
		}

		// NEITHER FILTER IS EVERY PUSH, a tag's among them.
		if len(on.Push.Tags)+len(on.Push.Branches) == 0 {
			t.Errorf("%s starts on every push, an actions tag's too", p)
		}

		for _, pattern := range on.Push.Tags {
			filters++

			if ok, err := path.Match(pattern, "actions/"+actionsRelease); err != nil || ok {
				t.Errorf("%s starts on an actions tag (pattern %q, %v)", p, pattern, err)
			}
		}
	}

	if filters == 0 {
		t.Error("no workflow starts on a tag, so nothing was checked; release.yml used to")
	}
}

// THE ACTIONS' TAG COMES AFTER THE RELEASE AND ITS MAJOR, in a job of its own, so
// its failure is not the release's and it can be run again alone.
func TestTheActionsTagIsPublishedAfterTheReleaseByAJobOfItsOwn(t *testing.T) {
	t.Parallel()

	body, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "cut-release.yml"))
	if err != nil {
		t.Fatalf("read cut-release workflow: %v", err)
	}

	var doc struct {
		Jobs map[string]struct {
			Needs       needs             `yaml:"needs"`
			Permissions map[string]string `yaml:"permissions"`
			Steps       []struct {
				Run string            `yaml:"run"`
				Env map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatalf("parse cut-release workflow: %v", err)
	}

	job := doc.Jobs["publish-actions"]
	for _, need := range []string{"cut", "release", "advance-major"} {
		if !slices.Contains(job.Needs, need) {
			t.Errorf("publish-actions needs %v, want %s among them", job.Needs, need)
		}
	}

	if len(job.Permissions) != 1 || job.Permissions["contents"] != "write" {
		t.Errorf("publish-actions may do %v, want contents: write alone", job.Permissions)
	}

	ran := false
	for _, step := range job.Steps {
		if strings.Contains(step.Run, "scripts/publish-actions-tag.sh") {
			ran = step.Env["RELEASE_TAG"] == "${{ needs.cut.outputs.tag }}"
		}
	}

	if !ran {
		t.Error("publish-actions does not run publish-actions-tag.sh for the tag that was cut")
	}

	for name, other := range doc.Jobs {
		if slices.Contains(other.Needs, "publish-actions") {
			t.Errorf("%s waits for the actions' tag, so its failure would be that job's too", name)
		}
	}
}
