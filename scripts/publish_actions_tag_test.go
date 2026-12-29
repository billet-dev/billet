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

// ruleTools is a gh that answers the repository's rules with rule, or fails. As
// GitHub's, its listing names a rule set and not what it holds, and holds another
// after the one asked about.
func ruleTools(t *testing.T, rule string) string {
	t.Helper()

	if _, err := exec.LookPath("jq"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("jq is not installed, so no test of the actions' tag would run")
		}

		t.Skip("jq is not installed")
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rule.json"), []byte(rule), 0o600); err != nil {
		t.Fatalf("write the rule: %v", err)
	}

	gh := `#!/bin/bash
set -euo pipefail
dir=$(dirname "$0")
url= jq= paginate=
while [ $# -gt 0 ]; do
	case $1 in
	--jq) jq=$2; shift ;;
	--paginate) paginate=yes ;;
	repos/*) url=$1 ;;
	esac
	shift
done
[ -s "$dir/rule.json" ] || { echo "HTTP 503" >&2; exit 1; }
case $url in
repos/acme/billet/rulesets)
	[ -n "$paginate" ] || { echo "only the first page was asked for" >&2; exit 1; }
	jq -s '[.[0], (.[0] | .id = 8 | .target = "tag" | .enforcement = "active")] | map(del(.conditions, .rules))' "$dir/rule.json" | jq -r "$jq" ;;
repos/acme/billet/rulesets/7)
	[ ! -e "$dir/unread" ] || { echo "HTTP 502" >&2; exit 1; }
	jq -r "$jq" "$dir/rule.json" ;;
repos/acme/billet/rulesets/8)
	jq '.conditions.ref_name.include = ["refs/tags/other"]' "$dir/rule.json" | jq -r "$jq" ;;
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
	commit(t, repo, "before the release")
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
	cmd.Env = append(append(fixtureGitEnv(), "RELEASE_TAG="+tag, "STABLE_RELEASE="+tag,
		"GITHUB_REPOSITORY=acme/billet",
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

	if out, err := f.publish(t, actionsRelease,
		"GIT_AUTHOR_DATE=2001-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2001-01-01T00:00:00Z"); err != nil {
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

	// THE RELEASE'S OWN DATE, whatever the environment says the date is.
	when := strings.TrimSpace(gitOutput(t, f.repo, "show", "-s", "--format=%ct", f.release))
	bot := " github-actions[bot] <41898282+github-actions[bot]@users.noreply.github.com> " + when + " +0000\n"

	if !strings.Contains(commit, "\nauthor"+bot) || !strings.Contains(commit, "\ncommitter"+bot) {
		t.Errorf("the small commit is not the bot's at %s:\n%s", when, commit)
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
				if filepath.Base(p) == "action.yml" {
					called++
				}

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

	if read == 0 || called != 3 {
		t.Fatalf("read %d files calling %d actions; the actions are no longer where this looks", read, called)
	}
}

// A SECOND RUN CHANGES NOTHING, from a clone that never saw the published commit
// and whatever commit holds the content; one whose release would make other
// content fails and moves nothing.
func TestAPublishedActionsTagNeverMoves(t *testing.T) {
	t.Parallel()

	f := newActionsFixture(t)

	if out, err := f.publish(t, actionsRelease); err != nil {
		t.Fatalf("publish: %v\n%s", err, out)
	}

	// THE SAME TREE UNDER ANOTHER COMMIT, made where the clone cannot see it.
	fresh := actionsFixture{repo: t.TempDir(), remote: f.remote, tools: f.tools}
	fixtureGit(t, fresh.repo, "clone", "--quiet", "--no-tags", f.remote, ".")
	fixtureGit(t, fresh.repo, "fetch", "--quiet", "--no-tags", "origin",
		"refs/tags/"+actionsRelease+":refs/tags/"+actionsRelease)

	exact := strings.TrimSpace(gitOutput(t, f.remote, "-c", "user.name=a", "-c", "user.email=a@example.com",
		"commit-tree", "-m", "The same actions", "actions/"+actionsRelease+"^{tree}"))
	fixtureGit(t, f.remote, "update-ref", "refs/tags/actions/"+actionsRelease, exact)

	if out, err := fresh.publish(t, actionsRelease); err != nil {
		t.Fatalf("the second run failed: %v\n%s", err, out)
	}

	if got := f.at(t, "actions/"+actionsRelease); got != exact {
		t.Fatalf("a second run moved the tag from %s to %s", exact, got)
	}

	if got := f.at(t, "actions/v0"); got != exact {
		t.Fatalf("actions/v0 names %s, want the published commit %s", got, exact)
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

	if out, err := f.publish(t, actionsRelease); err != nil {
		t.Fatalf("publish %s: %v\n%s", actionsRelease, err, out)
	}

	older := f.at(t, "actions/"+actionsRelease)
	if got := f.at(t, "actions/v0"); older == "" || got != older {
		t.Fatalf("actions/v0 names %q, want the first release's %q", got, older)
	}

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

		newest := f.at(t, "actions/v0.93.0")
		if newest == "" || newest == older {
			t.Fatalf("the new release's tag is %q, the older one's %q", newest, older)
		}

		if got := f.at(t, "actions/v0"); got != newest {
			t.Errorf("after %s, actions/v0 names %s, want v0's release %s", tag, got, newest)
		}
	}
}

// A WITHDRAWN RELEASE IS NOT WHERE THE MOVING TAG GOES, though v0 still names it: the job
// that moves actions/v0 failed after v0 moved, the release was withdrawn, and the job was
// run again. It runs the workflow's own step, so the channel is asked there.
func TestTheActionsTagNeverMovesToAWithdrawnRelease(t *testing.T) {
	t.Parallel()

	run := publishActionsStep(t)

	for _, tc := range []struct {
		name, mark, says string
		elsewhere        bool
		moves, fails     bool
	}{
		{name: "the channel names it", mark: "echo " + actionsRelease, says: "actions/v0 names", moves: true},
		{name: "it was withdrawn", mark: "echo v0.91.0", says: "The stable channel names v0.91.0, not " + actionsRelease},
		{name: "the channel could not be read", mark: "echo v0.91.0\nexit 1", says: "could not be read", fails: true},
		{name: "nor read once v0 names another", mark: "exit 1", elsewhere: true, says: "could not be read", fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newActionsFixture(t)
			before := strings.TrimSpace(gitOutput(t, f.repo, "commit-tree", "-m", "the release before", actionsRelease+"^{tree}"))
			fixtureGit(t, f.repo, "push", "--quiet", "origin", before+":refs/tags/actions/v0")

			if tc.elsewhere {
				fixtureGit(t, f.repo, "push", "--quiet", "--force", "origin", before+":refs/tags/v0")
			}

			f.repo = checkedOut(t, f.repo, f.remote)

			body, err := os.ReadFile("publish-actions-tag.sh")
			if err != nil {
				t.Fatalf("read the script: %v", err)
			}

			dir := filepath.Join(f.repo, "scripts")
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatalf("make %s: %v", dir, err)
			}

			writeExecutable(t, filepath.Join(dir, "publish-actions-tag.sh"), string(body))
			writeExecutable(t, filepath.Join(dir, "mark-latest-release.sh"), "#!/bin/bash\n"+tc.mark+"\n")

			cmd := exec.CommandContext(t.Context(), "bash", "-c", run)
			cmd.Dir = f.repo
			cmd.Env = append(fixtureGitEnv(), "RELEASE_TAG="+actionsRelease, "GITHUB_REPOSITORY=acme/billet",
				"GITHUB_STEP_SUMMARY="+filepath.Join(t.TempDir(), "summary"),
				"PATH="+f.tools+string(os.PathListSeparator)+os.Getenv("PATH"))

			out, err := cmd.CombinedOutput()
			if (err != nil) != tc.fails || !strings.Contains(string(out), tc.says) {
				t.Fatalf("the step answered %v, want a failure %v saying %q:\n%s", err, tc.fails, tc.says, out)
			}

			exact := f.at(t, "actions/"+actionsRelease)
			if exact == "" {
				t.Fatalf("the release's own tag was not published:\n%s", out)
			}

			want := before
			if tc.moves {
				want = exact
			}

			if got := f.at(t, "actions/v0"); got != want {
				t.Errorf("actions/v0 names %s, want %s", got, want)
			}

			fetchedNoHistory(t, f.repo, f.release)
		})
	}
}

// checkedOut is main as a workflow's checkout leaves it, a clone of its last commit alone,
// with the release behind that commit, as it is once main has moved on.
func checkedOut(t *testing.T, repo, remote string) string {
	t.Helper()

	commit(t, repo, "main moved on")
	fixtureGit(t, repo, "push", "--quiet", "origin", "HEAD:refs/heads/main")

	clone := t.TempDir()
	fixtureGit(t, clone, "clone", "--quiet", "--depth=1", "--no-tags", "--branch=main", "file://"+remote, ".")

	return clone
}

// fetchedNoHistory holds a step to the release's own commit: all of billet's history took a
// job past its time on 2026-12-28.
func fetchedNoHistory(t *testing.T, clone, release string) {
	t.Helper()

	if got := strings.TrimSpace(gitOutput(t, clone, "rev-list", "--count", release)); got != "1" {
		t.Errorf("the step fetched %s commits of the release's history, want its own alone", got)
	}
}

// publishActionsStep is the script of the workflow's step that publishes the actions' tag.
func publishActionsStep(t *testing.T) string {
	t.Helper()

	body, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "cut-release.yml"))
	if err != nil {
		t.Fatalf("read cut-release workflow: %v", err)
	}

	var doc struct {
		Jobs map[string]struct {
			Steps []struct {
				Uses     string `yaml:"uses"`
				If       string `yaml:"if"`
				Run      string `yaml:"run"`
				Continue bool   `yaml:"continue-on-error"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatalf("parse cut-release workflow: %v", err)
	}

	for i, step := range doc.Jobs["publish-actions"].Steps {
		if strings.Contains(step.Run, "scripts/publish-actions-tag.sh") {
			if step.If != "" || step.Continue {
				t.Fatalf("the publishing step may be skipped or fail unseen: if %q, continue-on-error %v",
					step.If, step.Continue)
			}

			return step.Run
		}

		// GitHub skips every later step once one fails, the exact tag with them.
		if i > 0 && !step.Continue {
			t.Fatalf("a failure of step %d (%s) would skip the exact tag: it needs continue-on-error", i, step.Uses)
		}
	}

	t.Fatal("publish-actions has no step that runs publish-actions-tag.sh")

	return ""
}

// A TAG MADE SINCE THE LISTING IS NOT OVERWRITTEN: the push of an exact tag is
// never forced.
func TestAnActionsTagMadeMeanwhileIsLeftAlone(t *testing.T) {
	t.Parallel()

	f := newActionsFixture(t)

	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("find git: %v", err)
	}

	shim := "#!/bin/bash\nif [ \"$1\" = push ]; then\n\t'" + gitPath + "' -C '" + f.remote +
		"' update-ref refs/tags/actions/" + actionsRelease + " " + f.release + "\nfi\nexec '" + gitPath + "' \"$@\"\n"
	if err := forkSafeWriteFile(filepath.Join(f.tools, "git"), []byte(shim), 0o755); err != nil {
		t.Fatalf("write the git that races: %v", err)
	}

	out, err := f.publish(t, actionsRelease)
	if err == nil || !strings.Contains(out, "could not publish actions/"+actionsRelease) {
		t.Errorf("err %v, want the push refused:\n%s", err, out)
	}

	if got := f.at(t, "actions/"+actionsRelease); got != f.release {
		t.Errorf("the tag made meanwhile was moved to %s", got)
	}
}

// stripCalls takes an action's calls of its siblings out of its file.
func stripCalls(t *testing.T, p string) {
	t.Helper()

	body, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}

	body = regexp.MustCompile(`billet-dev/billet/actions/[a-z-]+@\S+`).ReplaceAll(body, []byte("./gone"))
	if err := os.WriteFile(p, body, 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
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
		"calls it does not know": {tag: "v0.92.1", says: "call each other 1 times",
			change: func(t *testing.T, f actionsFixture) {
				t.Helper()

				// Every call taken out, and one at this release's ref put in.
				for _, name := range []string{"build-push-action", "setup-docker-builder"} {
					stripCalls(t, filepath.Join(f.repo, "actions", name, "action.yml"))
				}

				p := filepath.Join(f.repo, "actions", "stickydisk", "action.yml")
				body, err := os.ReadFile(p)
				if err != nil {
					t.Fatalf("read %s: %v", p, err)
				}

				body = append(body, []byte("# billet-dev/billet/actions/stickydisk@v0.92.1\n")...)
				if err := os.WriteFile(p, body, 0o600); err != nil {
					t.Fatalf("write %s: %v", p, err)
				}

				fixtureGit(t, f.repo, "add", "-A")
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
		"a rule that cannot be read": {tag: actionsRelease, says: "could not read tag rule 7",
			change: func(t *testing.T, f actionsFixture) {
				t.Helper()

				if err := os.WriteFile(filepath.Join(f.tools, "unread"), nil, 0o600); err != nil {
					t.Fatalf("make the rule unreadable: %v", err)
				}
			}},
		"no rule in force": {tag: actionsRelease, says: "has no active rule",
			rule: new(strings.Replace(tagRule, `"active"`, `"disabled"`, 1))},
		"a rule on branches": {tag: actionsRelease, says: "has no active rule",
			rule: new(strings.Replace(tagRule, `"target":"tag"`, `"target":"branch"`, 1))},
		"a rule on other tags": {tag: actionsRelease, says: "has no active rule",
			rule: new(strings.Replace(tagRule, "refs/tags/actions/v*.*.*", "refs/tags/v*", 1))},
		"a rule with an exception": {tag: actionsRelease, says: "has no active rule",
			rule: new(strings.Replace(tagRule, `"exclude":[]`, `"exclude":["refs/tags/actions/v0.92.0"]`, 1))},
		"a rule this job may bypass": {tag: actionsRelease, says: "has no active rule",
			rule: new(strings.Replace(tagRule, `"id":7`, `"id":7,"current_user_can_bypass":"always"`, 1))},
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
// version, not the release a tree is, not the newest release by the pattern the
// channel and release.yml list with, and no workflow a pushed tag starts.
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
	run("plan-release.sh", "GITHUB_OUTPUT="+plan, "BILLET_CUT_PROTOCOL=preview-confirm", "GITHUB_REF=refs/heads/main")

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

	// THE PATTERN IS THOSE TWO'S ONLY GUARD, so each listing in them is run as written.
	listing := regexp.MustCompile(`git tag --list '([^']*)'`)

	for _, p := range []string{"advance-release-channel.sh", filepath.Join("..", ".github", "workflows", "release.yml")} {
		body, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}

		found := listing.FindAllSubmatch(body, -1)
		if len(found) == 0 {
			t.Errorf("%s lists no release tags as this looks for them", p)
		}

		for _, m := range found {
			if tags := gitOutput(t, f.repo, "tag", "--list", string(m[1])); strings.Contains(tags, "actions/") {
				t.Errorf("%s lists an actions tag as a release (%s)", p, m[1])
			}
		}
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

		tags, every := pushedTags(t, p, &doc.On)
		if every {
			t.Errorf("%s starts on every push, an actions tag's too", p)
		}

		for _, pattern := range tags {
			filters++

			// GITHUB'S ** CROSSES A SLASH and its * does not.
			expr := strings.NewReplacer(`\*\*`, `.*`, `\*`, `[^/]*`).Replace(regexp.QuoteMeta(pattern))
			for _, tag := range []string{"actions/" + actionsRelease, "actions/v0"} {
				if regexp.MustCompile("^" + expr + "$").MatchString(tag) {
					t.Errorf("%s starts on the tag %s (pattern %q)", p, tag, pattern)
				}
			}
		}
	}

	if filters == 0 {
		t.Error("no workflow starts on a tag, so nothing was checked; release.yml used to")
	}
}

// pushedTags is the tag patterns whose push starts a workflow, and whether every
// push does: one named with no filter at all, in any of the ways YAML has.
func pushedTags(t *testing.T, name string, on *yaml.Node) ([]string, bool) {
	t.Helper()

	switch on.Kind {
	case yaml.ScalarNode:
		return nil, on.Value == "push"
	case yaml.SequenceNode:
		return nil, slices.ContainsFunc(on.Content, func(n *yaml.Node) bool { return n.Value == "push" })
	case yaml.MappingNode:
	default:
		t.Fatalf("%s says what starts it in a way this does not read", name)
	}

	for i := 0; i+1 < len(on.Content); i += 2 {
		if on.Content[i].Value != "push" {
			continue
		}

		var push struct {
			Tags     []string `yaml:"tags"`
			Branches []string `yaml:"branches"`
		}
		if err := on.Content[i+1].Decode(&push); err != nil {
			t.Fatalf("read what starts %s: %v", name, err)
		}

		return push.Tags, len(push.Tags)+len(push.Branches) == 0
	}

	return nil, false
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
			If          string            `yaml:"if"`
			Tolerated   any               `yaml:"continue-on-error"`
			Steps       []struct {
				Run       string            `yaml:"run"`
				Env       map[string]string `yaml:"env"`
				If        string            `yaml:"if"`
				Tolerated any               `yaml:"continue-on-error"`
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

	if job.If != "" || job.Tolerated != nil {
		t.Errorf("publish-actions runs if %q and tolerates %v, want neither", job.If, job.Tolerated)
	}

	// THE CALL IS PIPED, so without pipefail before it a refusal is a green job.
	call := regexp.MustCompile(`\Aset -euo pipefail\n(?s:.*\n)?scripts/publish-actions-tag\.sh[ \n]`)
	ran := false

	for _, step := range job.Steps {
		if call.MatchString(step.Run) {
			ran = step.If == "" && step.Tolerated == nil &&
				step.Env["RELEASE_TAG"] == "${{ needs.cut.outputs.tag }}" && step.Env["GH_TOKEN"] == "${{ github.token }}"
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
