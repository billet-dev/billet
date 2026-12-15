package runnerrelease

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"

	"gopkg.in/yaml.v3"
)

// The step that pushes the bump's branch and keeps its issue, as the workflow names it.
const bumpStep = "Push the bump's branch and keep its issue"

// workflowFile is the runner-release workflow as GitHub decodes it: its permissions, its concurrency and each
// step's name, inputs and script.
type workflowFile struct {
	Permissions map[string]string `yaml:"permissions"`
	Concurrency struct {
		Group            string `yaml:"group"`
		CancelInProgress bool   `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
	Jobs map[string]struct {
		Permissions map[string]string `yaml:"permissions"`
		Steps       []struct {
			Name string            `yaml:"name"`
			ID   string            `yaml:"id"`
			If   string            `yaml:"if"`
			Uses string            `yaml:"uses"`
			With map[string]string `yaml:"with"`
			Env  map[string]string `yaml:"env"`
			Run  string            `yaml:"run"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func readWorkflow(t *testing.T) workflowFile {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "runner-release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var w workflowFile
	if err := yaml.Unmarshal(raw, &w); err != nil {
		t.Fatalf("decode the workflow: %v", err)
	}

	return w
}

// stepRun is the script of the job's step named name, as GitHub hands it to bash.
func stepRun(t *testing.T, name string) string {
	t.Helper()

	for _, step := range readWorkflow(t).Jobs["check"].Steps {
		if step.Name == name {
			return step.Run
		}
	}
	t.Fatalf("the workflow has no step %q", name)

	return ""
}

// THE WORKFLOW HOLDS NO PULL-REQUEST PERMISSION, its job exactly what it writes, one run at a time, on main:
// the repository keeps GitHub Actions from creating pull requests (2026-12-15), so asking would only widen
// the token; two runs at once could open two issues; and a run dispatched on another ref would read that
// ref's pin.
func TestTheReleaseBumpWorkflowHoldsOnlyWhatItWrites(t *testing.T) {
	t.Parallel()

	w := readWorkflow(t)
	if w.Permissions == nil || len(w.Permissions) != 0 {
		t.Errorf("the workflow grants %v to every job; it says `permissions: {}`", w.Permissions)
	}
	want := map[string]string{"contents": "write", "issues": "write"}
	if got := w.Jobs["check"].Permissions; !reflect.DeepEqual(got, want) {
		t.Errorf("the job holds %v, want exactly %v", got, want)
	}
	if w.Concurrency.Group == "" || strings.Contains(w.Concurrency.Group, "${{") || w.Concurrency.CancelInProgress {
		t.Errorf("concurrency is %+v; want one fixed group whose runs wait rather than cancel", w.Concurrency)
	}
	steps := w.Jobs["check"].Steps
	if len(steps) == 0 || !strings.HasPrefix(steps[0].Uses, "actions/checkout@") ||
		steps[0].With["ref"] != "refs/heads/main" {
		t.Errorf("the job's first step is %+v; want main checked out, whatever ref started the run", steps)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "runner-release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "gh pr ") || strings.Contains(string(raw), "pull-requests") {
		t.Error("the workflow touches pull requests")
	}
}

// THE STEP RUNS ON EVERY RUN, GIVEN WHAT THE READ STEP SAID: it closes a taken-up release's issue, which a
// condition on the versions would skip, and each value it reads is one the read step writes.
func TestTheBumpStepIsWiredToTheReadStep(t *testing.T) {
	t.Parallel()

	steps := readWorkflow(t).Jobs["check"].Steps
	read, bump := -1, -1
	for i, step := range steps {
		switch {
		case step.ID == "read":
			read = i
		case step.Name == bumpStep:
			bump = i
		}
	}
	if read < 0 || bump < read {
		t.Fatalf("the read step is at %d and the bump at %d; want the read first", read, bump)
	}
	if cond := steps[bump].If; cond != "" {
		t.Errorf("the bump step runs only if %q; it runs on every run", cond)
	}
	want := map[string]string{
		"GH_TOKEN": "${{ github.token }}", "REPOSITORY": "${{ github.repository }}",
		"VERSION": "${{ steps.read.outputs.version }}", "SHA": "${{ steps.read.outputs.sha }}",
		"SHA_LINUX_ARM64": "${{ steps.read.outputs.sha_linux_arm64 }}",
		"SHA_OSX_ARM64":   "${{ steps.read.outputs.sha_osx_arm64 }}",
		"SHA_WIN_X64":     "${{ steps.read.outputs.sha_win_x64 }}",
		"CURRENT":         "${{ steps.read.outputs.current }}", "PUBLISHED": "${{ steps.read.outputs.published }}",
		"DEADLINE": "${{ steps.read.outputs.deadline }}",
	}
	if !reflect.DeepEqual(steps[bump].Env, want) {
		t.Errorf("the bump step is given\n%v\nwant\n%v", steps[bump].Env, want)
	}
	for name, value := range want {
		output, ok := strings.CutPrefix(value, "${{ steps.read.outputs.")
		if !ok {
			continue
		}
		output = strings.TrimSuffix(output, " }}")
		if !strings.Contains(steps[read].Run, `echo "`+output+`=$`) {
			t.Errorf("%s reads the read step's %s, which it does not write", name, output)
		}
	}
}

// A VERSION IS THREE NUMBERS AND NOTHING ELSE, since it names a branch and a URL.
func TestAVersionIsThreeNumbers(t *testing.T) {
	t.Parallel()

	block := dedent(workflowBlock(t, "BILLET_VERSION_CHECK"))
	for version, ok := range map[string]bool{"2.339.0": true, "10.0.12": true, "2.340.0#1": false, "2.340": false,
		"v2.340.0": false, "2.340.0-rc1": false, "": false, "2.340.0\n": false} {
		cmd := exec.CommandContext(t.Context(), "bash", "-c", "set -euo pipefail\nversion=$1\n"+block, "check", version)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C"}
		if err := cmd.Run(); (err == nil) != ok {
			t.Errorf("the version %q was taken %t, want %t", version, err == nil, ok)
		}
	}
}

// THE READ STEP WRITES EACH PLATFORM'S OWN CHECKSUM, AND WHAT THE BUMP STEP READS: run as GitHub runs it,
// decoded from the workflow, with a release whose every platform has a digest of its own, it writes the
// outputs the bump step is given, each the value it names. The extraction's own test reads its variables
// before they are written, so a copy-paste in the writing would pass it.
func TestTheReadStepWritesWhatTheReleaseSays(t *testing.T) {
	t.Parallel()

	for _, tool := range []string{"jq", "bash", "awk"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("the step runs %s; nothing here can fake it", tool)
		}
	}
	if err := exec.CommandContext(t.Context(), "date", "-u", "-d", "@0", "+%Y").Run(); err != nil {
		t.Skip("the deadline is GNU date's arithmetic, as the hosted runner has it")
	}

	var run string
	for _, step := range readWorkflow(t).Jobs["check"].Steps {
		if step.ID == "read" {
			run = step.Run
		}
	}
	if run == "" {
		t.Fatal("the workflow has no read step")
	}

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "internal", "runnerrelease"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "internal", "runnerrelease", "pinned.txt"),
		[]byte("9.998.0 old\nlinux-arm64 old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	digests := map[string]string{"linux-x64": strings.Repeat("a", 64), "linux-arm64": strings.Repeat("b", 64),
		"osx-arm64": strings.Repeat("c", 64), "win-x64": strings.Repeat("d", 64), "win-arm64": strings.Repeat("e", 64)}
	var notes strings.Builder
	for platform, digest := range digests {
		fmt.Fprintf(&notes, "<!-- BEGIN SHA %s -->%s<!-- END SHA %s -->\n", platform, digest, platform)
	}
	release := fmt.Sprintf(`{"tag_name":"v9.999.0","published_at":"2026-12-10T10:41:57Z","body":%q}`, notes.String())
	if err := os.WriteFile(filepath.Join(dir, "release.json"), []byte(release), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	curl := "#!/usr/bin/env bash\nset -eu\nfor a in \"$@\"; do last=$a; done\n" +
		"[ \"$last\" = https://api.github.com/repos/actions/runner/releases/latest ] || exit 22\ncat \"$FAKE_RELEASE\"\n"
	if err := forkSafeWriteFile(filepath.Join(bin, "curl"), []byte(curl), 0o755); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "output")

	cmd := exec.CommandContext(t.Context(), "bash", "-e", "-c", run)
	cmd.Dir = dir
	cmd.Env = minimalEnv(dir, "PATH="+bin+":"+os.Getenv("PATH"), "GH_TOKEN=unused",
		"FAKE_RELEASE="+filepath.Join(dir, "release.json"), "GITHUB_OUTPUT="+output)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the read step failed (%v):\n%s", err, out)
	}

	raw, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		name, value, _ := strings.Cut(line, "=")
		got[name] = value
	}
	want := map[string]string{"version": "9.999.0", "current": "9.998.0", "published": "2026-12-10T10:41:57Z",
		"deadline": "2027-01-09", "sha": digests["linux-x64"], "sha_linux_arm64": digests["linux-arm64"],
		"sha_osx_arm64": digests["osx-arm64"], "sha_win_x64": digests["win-x64"]}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the read step wrote\n%v\nwant\n%v", got, want)
	}
}

// THE DEADLINE IS THIRTY DAYS FROM A PUBLICATION THAT IS ONE, and no run comes of one that is not: GNU date
// reads "" as today and a failed inner date as 1970, each a plausible wrong deadline.
func TestTheDeadlineIsThirtyDaysFromAPublicationThatIsOne(t *testing.T) {
	t.Parallel()

	if err := exec.CommandContext(t.Context(), "date", "-u", "-d", "@0", "+%Y").Run(); err != nil {
		t.Skip("the deadline is GNU date's arithmetic, as the hosted runner has it")
	}
	block := dedent(workflowBlock(t, "BILLET_DEADLINE"))
	run := func(release string) (string, error) {
		cmd := exec.CommandContext(t.Context(), "bash", "-c",
			"set -euo pipefail\nversion=9.999.0\nbody=$(cat)\n"+block+"\nprintf '%s' \"$deadline\"\n")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C"}
		cmd.Stdin = strings.NewReader(release)
		out, err := cmd.Output()

		return string(out), err
	}

	if got, err := run(`{"published_at":"2026-12-10T10:41:57Z"}`); err != nil || got != "2027-01-09" {
		t.Errorf("a release published 2026-12-10 has its deadline at %q (%v), want 2027-01-09", got, err)
	}
	for _, release := range []string{`{}`, `{"published_at":null}`, `{"published_at":""}`,
		`{"published_at":"yesterday"}`, `{"published_at":"2026-13-45T99:99:99Z"}`} {
		if got, err := run(release); err == nil {
			t.Errorf("a release %s gave the deadline %q", release, got)
		}
	}
}

// bumpFixture is a repository as origin, holding main at pin 9.998.0, and what the fake gh answers.
type bumpFixture struct {
	root, origin string
	// pages is what `gh api --paginate` prints for the open issues, one JSON array a page.
	pages []string
	// apiFails makes `gh api` fail.
	apiFails bool
	// remote, where set, is the origin the step's checkout pushes to in place of the fixture's.
	remote string
	// git is what the step's git does besides what git does: "race" makes the bump's branch at main on origin
	// just before a push, as a person's push between the check and the push would; "push" fails a push and
	// "diff" a comparison, each as git does when it could not.
	gitDoes string
}

// minimalEnv is what a subprocess of these tests is given: of the machine running them only PATH, so no
// inherited git directory, index or configuration can reach a fixture; extra comes last and wins.
func minimalEnv(home string, extra ...string) []string {
	return append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C"}, extra...)
}

func (f *bumpFixture) git(t *testing.T, dir string, args ...string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = minimalEnv(f.root)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}

	return strings.TrimSpace(string(out))
}

func newBumpFixture(t *testing.T) *bumpFixture {
	t.Helper()

	for _, tool := range []string{"git", "jq", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("the step runs %s; nothing here can fake it", tool)
		}
	}

	f := &bumpFixture{root: t.TempDir(), pages: []string{"[]"}}
	f.origin = filepath.Join(f.root, "origin.git")
	seed := filepath.Join(f.root, "seed")
	f.git(t, f.root, "init", "-q", "--bare", "-b", "main", f.origin)
	f.git(t, f.root, "init", "-q", "-b", "main", seed)
	if err := os.MkdirAll(filepath.Join(seed, "internal", "runnerrelease"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "internal", "runnerrelease", "pinned.txt"),
		[]byte("9.998.0 old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(t, seed, "add", ".")
	f.git(t, seed, "-c", "user.name=seed", "-c", "user.email=seed@example.invalid", "commit", "-qm", "seed")
	f.git(t, seed, "push", "-q", f.origin, "main")

	return f
}

// ref is what origin holds at ref, empty where it holds none.
func (f *bumpFixture) ref(t *testing.T, ref string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", "--git-dir", f.origin, "rev-parse", "--verify", "-q", ref)
	cmd.Env = minimalEnv(f.root)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(out))
}

// ghCall is one invocation of the fake gh, its arguments as given.
type ghCall []string

// The fake gh: every call's arguments in a file of their own, numbered, and the open issues' pages for
// `gh api`, or its failure.
//
// It answers only the repository's open issues, and every page only to --paginate: without it gh answers the
// first page, so a step that did not page would be seen to miss what the second holds.
const fakeGH = `#!/usr/bin/env bash
set -eu
n=$(find "$FAKE_GH_CALLS" -type f | wc -l)
printf '%s\0' "$@" > "$FAKE_GH_CALLS/$(printf '%04d' "$n")"
if [ "$1" = api ]; then
  [ "$FAKE_GH_API_FAILS" = 0 ] || { echo "gh: HTTP 502" >&2; exit 1; }
  paginate=0
  path=
  for a in "${@:2}"; do
    case "$a" in
      --paginate) paginate=1 ;;
      -*) echo "gh: the fake does not know $a" >&2; exit 2 ;;
      *) path=$a ;;
    esac
  done
  [ "$path" = "repos/acme/billet/issues?state=open&per_page=100" ] || { echo "gh: no such fixture $path" >&2; exit 2; }
  # PAGED, ONE ARRAY OF EVERY PAGE'S ISSUES, as gh joins a REST array's pages it writes to a pipe.
  if [ "$paginate" = 1 ]; then jq -cs 'add' "$FAKE_GH_PAGES"; else head -n 1 "$FAKE_GH_PAGES"; fi
fi
`

// The step's git: the real one, but for what FAKE_GIT asks of it.
const fakeGit = `#!/usr/bin/env bash
set -eu
case "$FAKE_GIT:$1" in
  race:push) "$REAL_GIT" --git-dir "$FAKE_GIT_ORIGIN" update-ref refs/heads/runner-release/9.999.0 refs/heads/main ;;
  push:push) echo "fatal: the remote end hung up" >&2; exit 128 ;;
  diff:diff) echo "fatal: bad object" >&2; exit 128 ;;
esac
exec "$REAL_GIT" "$@"
`

// stepEnv is the step's environment as the workflow gives it, for a release version over the pin 9.998.0.
func stepEnv(version string) []string {
	return []string{"GH_TOKEN=unused", "VERSION=" + version, "CURRENT=9.998.0",
		"PUBLISHED=2026-12-10T10:41:57Z", "DEADLINE=2027-01-09", "REPOSITORY=acme/billet",
		"SHA=" + strings.Repeat("a", 64), "SHA_LINUX_ARM64=" + strings.Repeat("b", 64),
		"SHA_OSX_ARM64=" + strings.Repeat("c", 64), "SHA_WIN_X64=" + strings.Repeat("d", 64)}
}

// run runs the workflow's own step, decoded from it, as GitHub runs it (bash -e) in a checkout of origin's
// main with the fake gh and env, and answers what gh was asked, what the step said and how it ended.
func (f *bumpFixture) run(t *testing.T, env ...string) ([]ghCall, string, error) {
	t.Helper()

	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	f.git(t, dir, "clone", "-q", f.origin, work)
	if f.remote != "" {
		f.git(t, work, "remote", "set-url", "origin", f.remote)
	}

	bin, calls := filepath.Join(dir, "bin"), filepath.Join(dir, "calls")
	for _, d := range []string{bin, calls} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pages := filepath.Join(dir, "pages")
	if err := os.WriteFile(pages, []byte(strings.Join(f.pages, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fails := "0"
	if f.apiFails {
		fails = "1"
	}
	if err := forkSafeWriteFile(filepath.Join(bin, "gh"), []byte(fakeGH), 0o755); err != nil {
		t.Fatal(err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if err := forkSafeWriteFile(filepath.Join(bin, "git"), []byte(fakeGit), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "bash", "-e", "-c", stepRun(t, bumpStep))
	cmd.Dir = work
	cmd.Env = minimalEnv(dir, append([]string{"PATH=" + bin + ":" + os.Getenv("PATH"),
		"FAKE_GH_CALLS=" + calls, "FAKE_GH_PAGES=" + pages, "FAKE_GH_API_FAILS=" + fails,
		"REAL_GIT=" + realGit, "FAKE_GIT=" + f.gitDoes, "FAKE_GIT_ORIGIN=" + f.origin}, env...)...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()

	entries, readErr := os.ReadDir(calls)
	if readErr != nil {
		t.Fatal(readErr)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	got := make([]ghCall, 0, len(names))
	for _, n := range names {
		raw, err := os.ReadFile(filepath.Join(calls, n))
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00"))
	}

	return got, out.String(), err
}

// forkSafeWriteFile writes an executable a test is about to run, under syscall.ForkLock, which every os/exec
// start holds while it creates its child: a fork by another parallel test while this file is open for
// writing would inherit the descriptor, and exec of the file would fail with ETXTBSY (Go issue 22315).
func forkSafeWriteFile(name string, data []byte, perm os.FileMode) error {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	return os.WriteFile(name, data, perm)
}

// issueCalls is the calls that create, edit or close an issue, each as its verb and its first argument.
func issueCalls(calls []ghCall) []string {
	var out []string
	for _, c := range calls {
		if len(c) >= 3 && c[0] == "issue" {
			out = append(out, c[1]+" "+c[2])
		}
	}

	return out
}

// flag is the value a call gave a flag.
func flag(c ghCall, name string) string {
	if i := slices.Index(c, name); i >= 0 && i+1 < len(c) {
		return c[i+1]
	}

	return ""
}

// lastIssueCall is the last call that created, edited or closed an issue.
func lastIssueCall(t *testing.T, calls []ghCall) ghCall {
	t.Helper()

	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i][0] == "issue" {
			return calls[i]
		}
	}
	t.Fatal("no issue was created, edited or closed")

	return nil
}

// openIssue is one open issue as the issues API lists it, a pull request if pull.
func openIssue(number int, title string, pull bool) string {
	if pull {
		return fmt.Sprintf(`{"number":%d,"title":%q,"pull_request":{"url":"x"}}`, number, title)
	}

	return fmt.Sprintf(`{"number":%d,"title":%q}`, number, title)
}

const (
	titleNew = "Runner: actions/runner 9.999.0 is out; open its PR from runner-release/9.999.0"
	titleOld = "Runner: actions/runner 9.998.0 is out; open its PR from runner-release/9.998.0"
	newRef   = "refs/heads/runner-release/9.999.0"
)

// A NEW RELEASE PUSHES ITS BRANCH ONCE AND OPENS ONE ISSUE SAYING WHAT A PERSON NEEDS: the branch, the URL
// that opens its pull request, every checksum beside its platform and the release's thirty-day mark.
func TestANewReleasePushesItsBranchAndOpensItsIssue(t *testing.T) {
	t.Parallel()

	f := newBumpFixture(t)
	f.pages = []string{"[]", "[]"}
	calls, out, err := f.run(t, stepEnv("9.999.0")...)
	if err != nil {
		t.Fatalf("the step failed (%v):\n%s", err, out)
	}

	pushed := f.ref(t, newRef)
	if pushed == "" {
		t.Fatalf("no branch was pushed:\n%s", out)
	}
	pin := f.git(t, f.root, "--git-dir", f.origin, "show", pushed+":internal/runnerrelease/pinned.txt")
	if want := "9.999.0 " + strings.Repeat("a", 64) + "\nlinux-arm64 " + strings.Repeat("b", 64) + "\nosx-arm64 " +
		strings.Repeat("c", 64) + "\nwin-x64 " + strings.Repeat("d", 64); pin != want {
		t.Errorf("the branch pins\n%s\nwant\n%s", pin, want)
	}
	if subject := f.git(t, f.root, "--git-dir", f.origin, "log", "-1", "--format=%s", pushed); subject !=
		"Runner: take up actions/runner 9.999.0" {
		t.Errorf("the pushed commit is %q", subject)
	}
	// SIGNED OFF AS ITS AUTHOR, the bot: the DCO check exempts by who opened the pull request, and a maintainer
	// opens this one.
	author := f.git(t, f.root, "--git-dir", f.origin, "log", "-1", "--format=%an <%ae>", pushed)
	if trailers := f.git(t, f.root, "--git-dir", f.origin, "log", "-1", "--format=%(trailers:key=Signed-off-by,valueonly)", pushed); trailers != author ||
		author != "github-actions[bot] <41898282+github-actions[bot]@users.noreply.github.com>" {
		t.Errorf("the commit by %q is signed off by %q", author, trailers)
	}
	if main := f.git(t, f.root, "--git-dir", f.origin, "show", "refs/heads/main:internal/runnerrelease/pinned.txt"); main != "9.998.0 old" {
		t.Errorf("main now pins %q; only the branch moves", main)
	}

	if got := issueCalls(calls); !reflect.DeepEqual(got, []string{"create --repo"}) {
		t.Fatalf("gh was asked %v, want one issue created", got)
	}
	create := lastIssueCall(t, calls)
	if flag(create, "--title") != titleNew || flag(create, "--repo") != "acme/billet" {
		t.Errorf("the issue is %q in %q", flag(create, "--title"), flag(create, "--repo"))
	}
	body := flag(create, "--body")
	for _, want := range []string{
		"`runner-release/9.999.0` holds the bump, pushed by this run",
		"https://github.com/acme/billet/compare/main...runner-release/9.999.0?expand=1",
		"thirty days end on 2027-01-09**",
		"published on 2026-12-10T10:41:57Z. The pin is `9.998.0`",
		"| linux-x64 | `" + strings.Repeat("a", 64) + "` |",
		"| linux-arm64 | `" + strings.Repeat("b", 64) + "` |",
		"| osx-arm64 | `" + strings.Repeat("c", 64) + "` |",
		"| win-x64 | `" + strings.Repeat("d", 64) + "` |",
		"`billet images pull --verify`",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the body does not say %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "\\`") || strings.Contains(body, "$") || strings.Contains(body, "hosted runner") {
		t.Errorf("the body carries an escape, an unexpanded variable or a boot no hosted runner makes:\n%s", body)
	}
}

// A BRANCH ALREADY THERE IS NEVER OVERWRITTEN, AND ITS ISSUE IS KEPT, NOT OPENED AGAIN: one holding the same pin
// is reused, one holding another is said to differ, and the issue found on any page by its exact title, a pull
// request of that title aside, has its body edited.
func TestABranchAlreadyThereIsReusedOrSaidToDiffer(t *testing.T) {
	t.Parallel()

	f := newBumpFixture(t)
	if _, out, err := f.run(t, stepEnv("9.999.0")...); err != nil {
		t.Fatalf("the first run failed (%v):\n%s", err, out)
	}
	pushed := f.ref(t, newRef)

	f.pages = []string{"[" + openIssue(3, titleNew, true) + "]",
		"[" + openIssue(1, "other", false) + "," + openIssue(7, titleNew, false) + "]"}
	calls, out, err := f.run(t, stepEnv("9.999.0")...)
	if err != nil {
		t.Fatalf("a second run failed (%v):\n%s", err, out)
	}
	if got := issueCalls(calls); !reflect.DeepEqual(got, []string{"edit 7"}) {
		t.Fatalf("gh was asked %v, want the open issue on the second page edited", got)
	}
	if body := flag(lastIssueCall(t, calls), "--body"); !strings.Contains(body, "is what this run renders") ||
		strings.Contains(body, "is not what") {
		t.Errorf("a reused branch is said as\n%s", body)
	}

	// THE SAME RELEASE, ANOTHER PIN: what a person did on the branch stays.
	calls, out, err = f.run(t, append(stepEnv("9.999.0"), "SHA="+strings.Repeat("e", 64))...)
	if err != nil {
		t.Fatalf("a run with another pin failed (%v):\n%s", err, out)
	}
	if body := flag(lastIssueCall(t, calls), "--body"); !strings.Contains(body, "is not what this run renders") ||
		!strings.Contains(body, "left as it is") {
		t.Errorf("a branch that differs is said as\n%s", body)
	}
	if again := f.ref(t, newRef); again != pushed {
		t.Errorf("the branch moved from %s to %s; it is never overwritten", pushed, again)
	}
}

// A BRANCH OF ANOTHER NAME ENDING THE SAME IS NOT THE BRANCH: ls-remote matches a ref's tail, so a branch
// whose name ends in the bump's whole ref answers its query, and the step pushes the bump's own beside it.
func TestABranchEndingTheSameIsNotTheBranch(t *testing.T) {
	t.Parallel()

	f := newBumpFixture(t)
	main := f.ref(t, "refs/heads/main")
	f.git(t, f.root, "--git-dir", f.origin, "update-ref", "refs/heads/old/refs/heads/runner-release/9.999.0", main)

	if _, out, err := f.run(t, stepEnv("9.999.0")...); err != nil {
		t.Fatalf("the step failed (%v):\n%s", err, out)
	}
	if pushed := f.ref(t, newRef); pushed == "" || pushed == main {
		t.Errorf("the bump's branch is %q, want the bump pushed beside the archived one", pushed)
	}
}

// ONE ISSUE STANDS, AND ONLY FOR THE NEWEST RELEASE WHILE THE PIN IS BEHIND IT: the pin's own release's
// issue is closed whether the newest is that release or a newer one; one the pin went past, two merged
// between polls, is closed too; and of two for the newest, the lowest number stands and the other is closed
// as its duplicate, never an issue as its own though two pages list it. Only a title exactly of the
// workflow's shape is the workflow's.
func TestOneIssueStandsForTheNewestRelease(t *testing.T) {
	t.Parallel()

	const titleSkipped = "Runner: actions/runner 9.997.0 is out; open its PR from runner-release/9.997.0"

	f := newBumpFixture(t)
	f.pages = []string{"[" + openIssue(4, titleOld, false) + "]"}
	calls, out, err := f.run(t, stepEnv("9.998.0")...)
	if err != nil {
		t.Fatalf("the step failed (%v):\n%s", err, out)
	}
	if got := issueCalls(calls); !reflect.DeepEqual(got, []string{"close 4"}) {
		t.Errorf("gh was asked %v, want the taken-up release's issue closed and nothing else", got)
	}
	if f.ref(t, "refs/heads/runner-release/9.998.0") != "" {
		t.Error("a release the pin holds had a branch pushed")
	}

	f.pages = []string{
		"[" + openIssue(9, titleNew, false) + "," + openIssue(2, titleSkipped, false) + "," + openIssue(7, titleNew, false) + "]",
		"[" + openIssue(4, titleOld, false) + "," + openIssue(7, titleNew, false) + "," +
			openIssue(8, titleNew+" ", false) + "," + openIssue(5, "Runner: actions/runner 9.998.0 is out", false) + "," +
			openIssue(6, "Runner: actions/runner 9.998.0 is out; open its PR from runner-release/9.997.0", false) + "]",
	}
	calls, out, err = f.run(t, stepEnv("9.999.0")...)
	if err != nil {
		t.Fatalf("the step failed (%v):\n%s", err, out)
	}
	if got, want := issueCalls(calls), []string{"close 2", "close 4", "close 9", "edit 7"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("gh was asked %v, want %v", got, want)
	}
	for _, c := range calls {
		if c[0] != "issue" || c[1] != "close" {
			continue
		}
		comment := flag(c, "--comment")
		switch c[2] {
		case "2":
			if !strings.Contains(comment, "the newest release is `9.999.0`") {
				t.Errorf("the skipped release's issue was closed saying %q", comment)
			}
		case "4":
			if comment != "The pin is now `9.998.0`." {
				t.Errorf("the taken-up release's issue was closed saying %q", comment)
			}
		case "9":
			if comment != "A duplicate of #7." {
				t.Errorf("the duplicate was closed saying %q", comment)
			}
		}
	}
}

// WHAT COULD NOT BE READ OR WRITTEN FAILS THE RUN, never reads as nothing and never as a branch that differs:
// a list of the issues that failed opens none; an origin git cannot reach fails at the read, before any push;
// a push that failed with no branch there says so; and a comparison git could not make tells nobody their
// branch differs.
func TestWhatCouldNotBeReadFailsTheRun(t *testing.T) {
	t.Parallel()

	f := newBumpFixture(t)
	f.apiFails = true
	calls, out, err := f.run(t, stepEnv("9.999.0")...)
	if err == nil || len(issueCalls(calls)) != 0 {
		t.Errorf("a failed list of the issues ended %v having asked %v:\n%s", err, issueCalls(calls), out)
	}

	f.apiFails = false
	f.remote = filepath.Join(f.root, "gone.git")
	calls, out, err = f.run(t, stepEnv("9.999.0")...)
	if err == nil || len(issueCalls(calls)) != 0 || strings.Contains(out, "could not push") {
		t.Errorf("an origin git cannot reach ended %v having asked %v:\n%s", err, issueCalls(calls), out)
	}

	f.remote, f.gitDoes = "", "push"
	calls, out, err = f.run(t, stepEnv("9.999.0")...)
	if err == nil || len(issueCalls(calls)) != 0 || !strings.Contains(out, "could not push runner-release/9.999.0, and it is not there") {
		t.Errorf("a failed push ended %v having asked %v:\n%s", err, issueCalls(calls), out)
	}

	f.gitDoes = ""
	if _, out, err := f.run(t, stepEnv("9.999.0")...); err != nil {
		t.Fatalf("the push failed (%v):\n%s", err, out)
	}
	f.gitDoes = "diff"
	calls, out, err = f.run(t, stepEnv("9.999.0")...)
	if err == nil || len(issueCalls(calls)) != 0 || !strings.Contains(out, "could not compare runner-release/9.999.0") {
		t.Errorf("a failed comparison ended %v having asked %v:\n%s", err, issueCalls(calls), out)
	}
}

// A BRANCH THAT APPEARED AFTER THE CHECK IS NOT FAST-FORWARDED: the push expects no branch, so one somebody made
// from main between the check and the push is refused, left where they put it, and said to differ.
func TestABranchThatAppearedAfterTheCheckIsLeftAsItIs(t *testing.T) {
	t.Parallel()

	f := newBumpFixture(t)
	main := f.ref(t, "refs/heads/main")
	f.gitDoes = "race"
	calls, out, err := f.run(t, stepEnv("9.999.0")...)
	if err != nil {
		t.Fatalf("the step failed (%v):\n%s", err, out)
	}
	if got := f.ref(t, newRef); got != main {
		t.Errorf("the branch made from main is at %s, want left at main's %s", got, main)
	}
	if body := flag(lastIssueCall(t, calls), "--body"); !strings.Contains(body, "is not what this run renders") {
		t.Errorf("a branch that appeared after the check is said as\n%s", body)
	}
}
