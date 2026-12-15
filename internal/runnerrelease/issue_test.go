package runnerrelease

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitRun runs git in dir and fails the test with its output if it fails.
func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}

	return strings.TrimSpace(string(out))
}

// runBranchBlock runs the workflow's own branch block in a checkout of origin's main whose work tree holds
// pinned, and answers the branch_state it set.
func runBranchBlock(t *testing.T, origin, pinned string) string {
	t.Helper()

	work := filepath.Join(t.TempDir(), "work")
	gitRun(t, filepath.Dir(work), "clone", "-q", origin, work)
	gitRun(t, work, "config", "user.name", "test")
	gitRun(t, work, "config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(work, "internal", "runnerrelease", "pinned.txt"), []byte(pinned),
		0o600); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "state")
	script := "set -euo pipefail\nbranch=runner-release/$VERSION\n" + dedent(workflowBlock(t, "BILLET_BRANCH")) +
		"\nprintf '%s' \"$branch_state\" > " + out + "\n"

	cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"VERSION=9.999.0", "PUBLISHED=2026-12-10T10:41:57Z", "CURRENT=9.998.0")
	if combined, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the branch block does not run (%v):\n%s\n--- script ---\n%s", err, combined, script)
	}

	state, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("the branch block set no state: %v", err)
	}

	return string(state)
}

// THE BRANCH IS PUSHED ONCE AND NEVER OVERWRITTEN (2026-12-15): the first run pushes it with the bump; a run
// that finds it holding the same pin reuses it; one that finds it holding another pin leaves it as it is and
// says it differs. Before, a second push was rejected and failed every daily run, and a force push would
// have thrown away whatever a person did on the branch.
func TestTheReleaseBumpWorkflowPushesTheBranchOnce(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("the block is git; nothing here can fake it")
	}

	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	seed := filepath.Join(root, "seed")
	gitRun(t, root, "init", "-q", "--bare", "-b", "main", origin)
	gitRun(t, root, "init", "-q", "-b", "main", seed)
	if err := os.MkdirAll(filepath.Join(seed, "internal", "runnerrelease"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "internal", "runnerrelease", "pinned.txt"),
		[]byte("9.998.0 old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, seed, "add", ".")
	gitRun(t, seed, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-qm", "seed")
	gitRun(t, seed, "push", "-q", origin, "main")

	const bump = "9.999.0 new\nlinux-arm64 b\n"

	if state := runBranchBlock(t, origin, bump); state != "pushed" {
		t.Fatalf("the first run set %q, want pushed", state)
	}
	pushed := gitRun(t, root, "--git-dir", origin, "rev-parse", "refs/heads/runner-release/9.999.0")
	if got := gitRun(t, root, "--git-dir", origin, "show", pushed+":internal/runnerrelease/pinned.txt"); got+"\n" != bump {
		t.Errorf("the pushed branch pins %q, want %q", got, bump)
	}
	if subject := gitRun(t, root, "--git-dir", origin, "log", "-1", "--format=%s", pushed); subject !=
		"Runner: take up actions/runner 9.999.0" {
		t.Errorf("the pushed commit is %q", subject)
	}

	if state := runBranchBlock(t, origin, bump); state != "reused" {
		t.Errorf("a run finding the same pin set %q, want reused", state)
	}
	if state := runBranchBlock(t, origin, "9.999.0 other\n"); state != "differs" {
		t.Errorf("a run finding another pin set %q, want differs", state)
	}
	if again := gitRun(t, root, "--git-dir", origin, "rev-parse", "refs/heads/runner-release/9.999.0"); again != pushed {
		t.Errorf("the branch moved from %s to %s; it is never overwritten", pushed, again)
	}
}

// renderIssue runs the workflow's own issue rendering with fixture values for a branch in state, and answers
// its title and body.
func renderIssue(t *testing.T, state string) (string, string) {
	t.Helper()

	dir := t.TempDir()
	script := "set -euo pipefail\nbranch=runner-release/$VERSION\nbranch_state=" + state + "\n" +
		dedent(workflowBlock(t, "BILLET_ISSUE_RENDER")) + "\n" +
		"printf '%s' \"$title\" > " + filepath.Join(dir, "title") + "\nprintf '%s' \"$body\" > " +
		filepath.Join(dir, "body") + "\n"

	cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
	cmd.Env = append(os.Environ(), "VERSION=9.999.0", "CURRENT=9.998.0", "PUBLISHED=2026-12-10T10:41:57Z",
		"REPOSITORY=acme/billet", "SHA="+strings.Repeat("a", 64), "SHA_LINUX_ARM64="+strings.Repeat("b", 64),
		"SHA_OSX_ARM64="+strings.Repeat("c", 64), "SHA_WIN_X64="+strings.Repeat("d", 64))
	if combined, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the issue rendering does not run (%v):\n%s\n--- script ---\n%s", err, combined, script)
	}

	title, err := os.ReadFile(filepath.Join(dir, "title"))
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(dir, "body"))
	if err != nil {
		t.Fatal(err)
	}

	return string(title), string(body)
}

// THE ISSUE SAYS WHAT A PERSON NEEDS TO OPEN THE PULL REQUEST: the branch, the compare URL, every checksum the
// bump pins beside its platform, and the date GitHub stops sending jobs, the release's plus thirty days; and
// a branch that differs is said, never passed off as the bump.
func TestTheReleaseBumpIssueSaysWhatAPersonNeeds(t *testing.T) {
	t.Parallel()

	if err := exec.CommandContext(t.Context(), "date", "-u", "-d", "@0", "+%Y").Run(); err != nil {
		t.Skip("the deadline is GNU date's arithmetic, as the hosted runner has it")
	}

	title, body := renderIssue(t, "pushed")
	if want := "Runner: actions/runner 9.999.0 is out; open its PR from runner-release/9.999.0"; title != want {
		t.Errorf("the title is %q, want %q", title, want)
	}
	for _, want := range []string{
		"`runner-release/9.999.0`",
		"https://github.com/acme/billet/compare/main...runner-release/9.999.0?expand=1",
		"on 2027-01-09**",
		"published on 2026-12-10T10:41:57Z. The pin is `9.998.0`",
		"| linux-x64 | `" + strings.Repeat("a", 64) + "` |",
		"| linux-arm64 | `" + strings.Repeat("b", 64) + "` |",
		"| osx-arm64 | `" + strings.Repeat("c", 64) + "` |",
		"| win-x64 | `" + strings.Repeat("d", 64) + "` |",
		"pushed by this run",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the body does not say %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "\\`") || strings.Contains(body, "$") {
		t.Errorf("the body carries an escape or a variable it did not expand:\n%s", body)
	}

	if _, reused := renderIssue(t, "reused"); !strings.Contains(reused, "is what this run renders") ||
		strings.Contains(reused, "not what this run renders") {
		t.Errorf("a reused branch is said as\n%s", reused)
	}
	if _, differs := renderIssue(t, "differs"); !strings.Contains(differs, "is not what this run renders") ||
		!strings.Contains(differs, "left as it is") {
		t.Errorf("a branch that differs is not said to:\n%s", differs)
	}
}

// THE WORKFLOW HOLDS NO PULL-REQUEST PERMISSION, and its job only what it writes: the repository keeps GitHub
// Actions from creating pull requests (2026-12-15), so asking for it would only widen the token.
func TestTheReleaseBumpWorkflowAsksForNoPullRequestPermission(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "runner-release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if strings.Contains(text, "pull-requests:") || strings.Contains(text, "gh pr create") {
		t.Error("the workflow asks for a pull-request permission or creates a pull request")
	}
	// NEVER WITH FORCE: a push replacing the branch would discard whatever a person did on it.
	if strings.Contains(text, "--force") || strings.Contains(text, "push -f") || strings.Contains(text, "+refs/") {
		t.Error("the workflow can force a push")
	}
	if !strings.Contains(text, "permissions: {}\n") ||
		!strings.Contains(text, "    permissions:\n      contents: write\n      issues: write\n") {
		t.Error("the workflow does not hold the job to contents and issues alone")
	}
}

// A GIT THAT COULD NOT ASK WHETHER THE BRANCH EXISTS FAILS THE RUN, never pushes as if it did not: only
// ls-remote's 2 is "no such ref".
func TestTheBranchBlockFailsWhenItCannotAsk(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("the block is git; nothing here can fake it")
	}

	work := t.TempDir()
	gitRun(t, work, "init", "-q", "-b", "main")
	gitRun(t, work, "remote", "add", "origin", filepath.Join(t.TempDir(), "gone.git"))

	script := "set -euo pipefail\nbranch=runner-release/$VERSION\n" + dedent(workflowBlock(t, "BILLET_BRANCH")) +
		"\necho \"state=$branch_state\"\n"
	cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "VERSION=9.999.0")
	out, err := cmd.CombinedOutput()
	if err == nil || strings.Contains(string(out), "state=") ||
		!strings.Contains(string(out), "could not read whether runner-release/9.999.0 exists") {
		t.Errorf("an origin git could not reach answered %v:\n%s", err, out)
	}
}
