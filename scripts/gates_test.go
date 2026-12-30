package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// THE GATE SCRIPTS ARE EXECUTED IN A TREE OF THEIR OWN. Each test copies the
// scripts it runs, the lock script and the pinned versions into a temporary
// checkout and puts stand-ins where the scripts would find the real work: the
// steps of the full gate, the verify, `go`, `nice`, golangci-lint. A script that
// stopped reading an override could then reach only a stand-in, never the real
// gate, which run from inside `go test` would run this suite inside itself; and
// the environment is sealed (gateEnv), so no startup file or inherited variable
// can put the real tools or the shared lock back in reach.

// gateFixture is a checkout in a new temporary directory; see gateFixtureAt.
func gateFixture(t *testing.T, scripts []string, pins bool, executables map[string]string) string {
	t.Helper()

	return gateFixtureAt(t, t.TempDir(), scripts, pins, executables)
}

// gateFixtureAt makes root a checkout holding copies of env.sh and the named gate
// scripts, the lock script and .github/tool-versions.env (unless pins is false),
// plus the given executables, each at its path under the checkout.
func gateFixtureAt(t *testing.T, root string, scripts []string, pins bool, executables map[string]string) string {
	t.Helper()

	copyInto := func(from, to string) {
		body, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}

		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			t.Fatal(err)
		}

		writeExecutable(t, to, string(body))
	}

	for _, script := range append([]string{"env.sh"}, scripts...) {
		copyInto(filepath.Join("gates", script), filepath.Join(root, "scripts", "gates", script))
	}

	copyInto("with-check-lock.sh", filepath.Join(root, "scripts", "with-check-lock.sh"))

	if pins {
		copyInto(filepath.Join("..", ".github", "tool-versions.env"), filepath.Join(root, ".github", "tool-versions.env"))
	}

	for rel, body := range executables {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		writeExecutable(t, path, body)
	}

	return root
}

// gateEnv is a sealed environment for a gate script: the test's own, less every
// variable the gate scripts or the shell read (so a script's defaults are what a
// case does not set, and no BASH_ENV, exported function or shell option runs
// first), with a private HOME, XDG_CACHE_HOME and TMPDIR, bin first on PATH when
// it is not empty, and extra, which replaces a variable of the same name.
func gateEnv(t *testing.T, bin string, extra ...string) []string {
	t.Helper()

	private := t.TempDir()
	env := []string{
		"HOME=" + filepath.Join(private, "home"),
		"XDG_CACHE_HOME=" + filepath.Join(private, "cache"),
		"TMPDIR=" + private,
	}

	for _, kv := range scriptEnv() {
		name, value, _ := strings.Cut(kv, "=")
		// A RUN INSIDE A GATE (premerge.sh runs these tests) hands nothing of its own
		// down: its slot, base and repository are its, never a fixture's.
		if strings.HasPrefix(name, "BASH_FUNC_") || strings.HasPrefix(name, "PREMERGE_") ||
			strings.HasPrefix(name, "VERIFY_HEAVY_") || strings.HasPrefix(name, "GIT_") || setIn(env, name) {
			continue
		}

		switch name {
		case "NICE", "TEST_PARALLEL", "GOEXPERIMENT", "GOOS", "GOARCH", "CGO_ENABLED", "CI", "CHECK_LOCK", "COVERPROFILE",
			"BILLET_NICED", "BILLET_TEST_POSTGRES_DSN", "BILLET_TEST_LEDGER", "BASH_ENV", "ENV", "SHELLOPTS", "BASHOPTS", "CDPATH",
			"GLOBIGNORE", "PWD", "OLDPWD", "VERIFY_BASE":
			continue
		case "PATH":
			if bin != "" {
				kv = "PATH=" + bin + string(os.PathListSeparator) + value
			}
		}

		env = append(env, kv)
	}

	var out []string

	for _, kv := range env {
		if name, _, _ := strings.Cut(kv, "="); !setIn(extra, name) {
			out = append(out, kv)
		}
	}

	return append(out, extra...)
}

// gateCommand runs the gate script at rel under root, from root, in a sealed
// environment with root/bin first on PATH.
func gateCommand(t *testing.T, root, rel string, extra ...string) *exec.Cmd {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), filepath.Join(root, rel))
	cmd.Dir = root
	cmd.Env = gateEnv(t, filepath.Join(root, "bin"), extra...)
	inGroup(cmd)

	return cmd
}

// recordArgv is shell that prints its arguments each in brackets, so one argument
// holding a space reads differently from two.
const recordArgv = `for a; do printf ' [%s]' "$a"; done; echo`

// argv is the line recordArgv prints for args.
func argv(args ...string) string {
	var b strings.Builder
	for _, a := range args {
		b.WriteString(" [" + a + "]")
	}

	return b.String()
}

// niceStandIn is a `nice` that insists on the gates' `-n 10`, marks the
// environment of what it runs, and runs it.
const niceStandIn = `#!/bin/sh
[ "$1" = -n ] && [ "$2" = 10 ] || { echo "nice was called as: $*" >&2; exit 97; }
shift 2
BILLET_NICED=yes exec "$@"
`

// lockHeld reports whether another process holds path's lock now, asked the way
// with-check-lock.sh's own probe asks it: a take that may not wait, whose status
// 75 means held.
func lockHeld(t *testing.T, path string) bool {
	t.Helper()

	var cmd *exec.Cmd

	switch {
	case lookPath("lockf"):
		cmd = exec.CommandContext(t.Context(), "lockf", "-k", "-t", "0", path, "true")
	case lookPath("flock"):
		cmd = exec.CommandContext(t.Context(), "flock", "-n", "-E", "75", path, "true")
	default:
		t.Fatal("no lock tool to probe with")
	}

	err := cmd.Run()
	if err == nil {
		return false
	}

	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 75 {
		return true
	}

	t.Fatalf("probe %s: %v", path, err)

	return false
}

// THE FULL GATE RUNS ITS STEPS UNDER THE SHARED LOCK, handing the lock script the
// path whole: its default steps (check-steps.sh beside it) run, and the lock is
// taken under an XDG_CACHE_HOME holding spaces.
func TestTheFullGateTakesTheSharedLock(t *testing.T) {
	t.Parallel()
	requireLockTool(t)

	root := gateFixture(t, []string{"check.sh"}, true, map[string]string{
		"scripts/gates/check-steps.sh": "#!/bin/sh\necho the steps ran\n",
	})
	xdg := filepath.Join(t.TempDir(), "a cache")

	out, err := gateCommand(t, root, "scripts/gates/check.sh", "XDG_CACHE_HOME="+xdg).CombinedOutput()
	if err != nil {
		t.Fatalf("gates/check.sh: %v (%s)", err, out)
	}

	if !strings.Contains(string(out), "the steps ran") {
		t.Errorf("the gate did not run its steps: %q", out)
	}

	if _, err := os.Stat(filepath.Join(xdg, "dev-gate.lock")); err != nil {
		t.Errorf("gates/check.sh did not take the shared lock under an XDG_CACHE_HOME with spaces: %v (%s)", err, out)
	}
}

// THE GATES HOLD THE LOCK FOR AS LONG AS THEIR WORK RUNS, not around a moment of
// it: while the full gate's steps or the verify are still running, the lock is
// held, and once they end it is free. The work holds until the test releases it,
// so the probe cannot land after it by chance.
func TestTheGatesHoldTheLockWhileTheyRun(t *testing.T) {
	t.Parallel()
	requireLockTool(t)

	for gate, work := range map[string]string{
		"check.sh":  "scripts/gates/check-steps.sh",
		"verify.sh": "scripts/verify-changed.sh",
	} {
		root := gateFixture(t, []string{gate}, true, map[string]string{work: "#!/bin/sh\n" + holdUntilReleased})
		dir := t.TempDir()
		lock := filepath.Join(dir, "gate.lock")
		held := filepath.Join(dir, "held")
		release := filepath.Join(dir, "release")

		cmd := exec.CommandContext(holderContext(t), filepath.Join(root, "scripts", "gates", gate), held, release)
		cmd.Dir = root
		cmd.Env = gateEnv(t, "", "CHECK_LOCK="+lock, "CI=true")
		inGroup(cmd)

		if err := cmd.Start(); err != nil {
			t.Fatalf("%s: start: %v", gate, err)
		}

		releaseAndReap(t, cmd, release)
		waitForLockFile(t, held, gate+": the work under the lock never started")

		if !lockHeld(t, lock) {
			t.Errorf("%s: the lock was free while the work it guards ran", gate)
		}

		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		if err := cmd.Wait(); err != nil {
			t.Fatalf("%s: %v", gate, err)
		}

		if lockHeld(t, lock) {
			t.Errorf("%s: the lock was still held after the gate ended", gate)
		}
	}
}

// THE VERIFY TAKES THE SHARED LOCK AND RUNS UNDER `nice -n 10` LOCALLY BY
// DEFAULT, and under no nice when CI runs it or NICE is set empty. The lock is
// taken under an XDG_CACHE_HOME holding spaces; verify-changed.sh is a stand-in
// that says whether it was niced, and `nice` is a stand-in first on PATH.
func TestTheVerifyRunsUnderNiceLocallyAndNotUnderCI(t *testing.T) {
	t.Parallel()
	requireLockTool(t)

	for name, tc := range map[string]struct {
		env  []string
		want string
	}{
		"local, by default": {want: "verified niced=yes"},
		"under CI":          {env: []string{"CI=true"}, want: "verified niced="},
		"local, lifted":     {env: []string{"NICE="}, want: "verified niced="},
	} {
		root := gateFixture(t, []string{"verify.sh"}, true, map[string]string{
			"scripts/verify-changed.sh": "#!/bin/sh\necho \"verified niced=${BILLET_NICED-}\"\n",
			"bin/nice":                  niceStandIn,
		})

		xdg := filepath.Join(t.TempDir(), "a cache")

		out, err := gateCommand(t, root, "scripts/gates/verify.sh", append(tc.env, "XDG_CACHE_HOME="+xdg)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: gates/verify.sh: %v (%s)", name, err, out)
		}

		if !strings.Contains(string(out), tc.want+"\n") {
			t.Errorf("%s: the verify ran as %q, want %q", name, out, tc.want)
		}

		if _, err := os.Stat(filepath.Join(xdg, "dev-gate.lock")); err != nil {
			t.Errorf("%s: gates/verify.sh did not take the shared lock: %v (%s)", name, err, out)
		}
	}
}

// THE GATE THAT TAKES EVERY ORDER PASSES ONLY WHERE THE TEST SAYS IT DID: a test that failed, was not found, was
// skipped, or took only some of the orders fails it, though go exits 0 for the last three.
func TestTheGateOfEveryOrderFailsWhereTheTestDidNotTakeThem(t *testing.T) {
	t.Parallel()

	const (
		took   = "    joborders_test.go:9: every order was taken: 12 orders of 3 cases\n"
		passed = "--- PASS: TestEveryOrderOfOneJobsAnswers (0.01s)\n"
	)

	for name, tc := range map[string]struct {
		said  string
		exit  int
		fails bool
	}{
		"every order taken":     {said: passed + took + "PASS\n"},
		"the test failed":       {said: "--- FAIL: TestEveryOrderOfOneJobsAnswers (0.01s)\n" + took, exit: 1, fails: true},
		"no such test":          {said: "testing: warning: no tests to run\nPASS\n", fails: true},
		"the test was skipped":  {said: "--- SKIP: TestEveryOrderOfOneJobsAnswers (0.00s)\nPASS\n", fails: true},
		"only some orders":      {said: passed + "    joborders_test.go:9: 2000 orders of each of 3 cases, chosen by chance from the seed 1\n", fails: true},
		"no order of any case":  {said: passed + "    joborders_test.go:9: every order was taken: 0 orders of 0 cases\n", fails: true},
		"another test said so":  {said: "--- PASS: TestAnother (0.01s)\n" + took, fails: true},
		"all taken, go failing": {said: passed + took, exit: 2, fails: true},
	} {
		root := gateFixture(t, []string{"orders.sh"}, true, map[string]string{
			"bin/go": "#!/bin/sh\nprintf '%s' \"$SAID\"\nprintf 'ran '\n" + recordArgv + "\nexit \"$EXIT\"\n",
		})

		out, err := gateCommand(t, root, "scripts/gates/orders.sh", "CI=true", "SAID="+tc.said,
			"EXIT="+strconv.Itoa(tc.exit)).CombinedOutput()
		if (err != nil) != tc.fails {
			t.Errorf("%s: gates/orders.sh gave %v, want a failure: %t\n%s", name, err, tc.fails, out)
		}

		if want := "ran " + argv("test", "-count=1", "-v", "-timeout", "15m", "-run", "^TestEveryOrderOfOneJobsAnswers$",
			"./internal/node"); !strings.Contains(string(out), want) {
			t.Errorf("%s: gates/orders.sh ran %s, want %s", name, out, want)
		}
	}

	// CI RUNS IT TOO, in the test job, which every change runs.
	ci, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}

	_, job, _ := strings.Cut(string(ci), "\n  test:\n")
	job, _, _ = strings.Cut(job, "\n  test-replay:\n")

	if !strings.Contains(job, "        if: matrix.shard == 'rest'\n        run: scripts/gates/orders.sh\n") {
		t.Error("CI's test job does not take every order")
	}
}

// raceSuite runs test.sh in a fixture whose `go` and `nice` are stand-ins, and
// answers the line go printed: whether it ran niced, and its arguments.
func raceSuite(t *testing.T, env ...string) string {
	t.Helper()

	root := gateFixture(t, []string{"test.sh"}, true, map[string]string{
		"bin/go":   "#!/bin/sh\nprintf 'niced=%s' \"${BILLET_NICED-}\"\n" + recordArgv + "\n",
		"bin/nice": niceStandIn,
	})

	out, err := gateCommand(t, root, "scripts/gates/test.sh", env...).CombinedOutput()
	if err != nil {
		t.Fatalf("gates/test.sh: %v (%s)", err, out)
	}

	return strings.TrimSpace(string(out))
}

// THE RACE SUITE TAKES THE LOCAL CAPS BY DEFAULT, AND CI'S RUN TAKES NONE: at
// most TEST_PARALLEL packages at once (4 unless set) under `nice -n 10` locally,
// go test's own -p and no nice under CI or with both set empty, over the whole
// tree with atomic coverage into the named profile.
func TestTheRaceSuiteTakesTheLocalCapsAndCIsNone(t *testing.T) {
	t.Parallel()

	suite := []string{"-race", "-count=1", "-timeout", "35m", "-covermode=atomic", "-coverprofile=c.out", "./..."}

	for name, tc := range map[string]struct {
		env  []string
		want string
	}{
		"local, by default":    {want: "niced=yes" + argv(append([]string{"test", "-p", "4"}, suite...)...)},
		"local, three at once": {env: []string{"TEST_PARALLEL=3"}, want: "niced=yes" + argv(append([]string{"test", "-p", "3"}, suite...)...)},
		"under CI":             {env: []string{"CI=true", "TEST_PARALLEL=3"}, want: "niced=" + argv(append([]string{"test"}, suite...)...)},
		"local, both lifted":   {env: []string{"NICE=", "TEST_PARALLEL="}, want: "niced=" + argv(append([]string{"test"}, suite...)...)},
	} {
		if got := raceSuite(t, append(tc.env, "COVERPROFILE=c.out")...); got != tc.want {
			t.Errorf("%s: the suite would run as %q, want %q", name, got, tc.want)
		}
	}
}

// THE LOCAL RACE SUITE IS CI'S: the arguments test.sh hands go under CI are the
// test and test-replay jobs' own go test, between them ./..., but for what changes
// only the output (-json, which each job pipes through jq, and the profile's name)
// and -vet=off (the gates vet in a step of their own; the local suite vetting again
// only adds a check).
func TestTheLocalRaceSuiteRunsCIsFlags(t *testing.T) {
	t.Parallel()

	var workflow struct {
		Jobs map[string]struct {
			Strategy struct {
				Matrix struct {
					Select []string `yaml:"select"`
				} `yaml:"matrix"`
			} `yaml:"strategy"`
			Env   map[string]string `yaml:"env"`
			Steps []struct {
				Run string            `yaml:"run"`
				Env map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readFile(t, filepath.Join("..", ".github", "workflows", "ci.yml"))), &workflow); err != nil {
		t.Fatal(err)
	}

	raceOf := func(job string) []string {
		var ci []string

		for _, step := range workflow.Jobs[job].Steps {
			for line := range strings.SplitSeq(strings.ReplaceAll(step.Run, "\\\n", " "), "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "go test -race ") {
					t.Errorf("the %s job runs `go test -race` without CGO_ENABLED=1, which the race detector needs "+
						"and the workflow's env turns off: %s", job, trimmed)
				}

				if rest, ok := strings.CutPrefix(trimmed, "CGO_ENABLED=1 go test -race "); ok {
					command, _, _ := strings.Cut(rest, " |")
					ci = append([]string{"test", "-race"}, strings.Fields(command)...)
				}
			}
		}

		if ci == nil {
			t.Fatalf("the %s job runs no `go test -race`", job)
		}

		return ci
	}

	// THE TWO JOBS ARE ./... BETWEEN THEM, with the same flags: test runs every package
	// but internal/replay ($pkgs, its Test step proving it names that package and leaves
	// it out), and test-replay runs that one.
	ci := raceOf("test")
	replay := raceOf("test-replay")

	local := strings.Split(strings.TrimPrefix(raceSuite(t, "CI=true"), "niced= ["), "] [")
	local[len(local)-1] = strings.TrimSuffix(local[len(local)-1], "]")

	normal := func(args []string) []string {
		var out []string

		for i := 0; i < len(args); i++ {
			a := args[i]
			if slices.Contains([]string{"-timeout", "-run", "-skip", "-tags", "-p", "-parallel", "-coverpkg"}, a) && i+1 < len(args) {
				a += "=" + args[i+1]
				i++
			}

			if a == "-json" || a == "-vet=off" || strings.HasPrefix(a, "-coverprofile=") {
				continue
			}

			if a == "$pkgs" || a == "./internal/replay" {
				a = "./..."
			}

			// THE SHARD'S SELECTION, which the matrix gives as -run and as -skip of one
			// pattern, so the two shards are the package between them.
			if a == "${{" || a == "matrix.select" || a == "}}" || a == `"$REPLAY_SHARD"` {
				continue
			}

			out = append(out, a)
		}

		slices.Sort(out)

		return out
	}

	if !slices.Equal(normal(ci), normal(local)) {
		t.Errorf("test.sh hands go %v and CI's test job runs %v", normal(local), normal(ci))
	}

	if !slices.Equal(normal(replay), normal(local)) {
		t.Errorf("test.sh hands go %v and CI's test-replay job runs %v", normal(local), normal(replay))
	}

	if !slices.Contains(ci, "$pkgs") || !slices.Contains(replay, "./internal/replay") {
		t.Errorf("the test job runs %v and test-replay %v; want every package but internal/replay, then it", ci, replay)
	}

	// $pkgs IS ./... LESS internal/replay ALONE, and the step fails where go list stops
	// naming it; test-replay runs it as two shards, -run and -skip of one pattern.
	var testRun string
	for _, step := range workflow.Jobs["test"].Steps {
		testRun += step.Run + "\n"
	}

	for _, line := range []string{
		"replay=github.com/billet-dev/billet/internal/replay",
		"all=$(go list ./...)",
		`if ! printf '%s\n' "$all" | grep -Fx "$replay" >/dev/null; then`,
		`pkgs=$(printf '%s\n' "$all" | grep -Fvx "$replay")`,
	} {
		if !strings.Contains(testRun, line) {
			t.Errorf("the test job's Test step does not say %q", line)
		}
	}

	if shards := workflow.Jobs["test-replay"].Strategy.Matrix.Select; !slices.Equal(shards, []string{"-run", "-skip"}) {
		t.Errorf("test-replay's shards select %q, want -run and -skip of one pattern", shards)
	}

	if !slices.Contains(replay, "${{") || !slices.Contains(replay, `"$REPLAY_SHARD"`) {
		t.Errorf("test-replay runs %v, not its shard's selection", replay)
	}

	// THE PATTERN IS THE ONE LIST'S (#2493), which the pre-merge gate splits by too, read
	// before the test that takes it and set nowhere else in the job.
	read, raced := -1, -1

	for i, step := range workflow.Jobs["test-replay"].Steps {
		if strings.Contains(step.Run, "pattern=$(scripts/race-shards.sh pattern internal/replay)\n"+
			`echo "REPLAY_SHARD=$pattern" >> "$GITHUB_ENV"`) {
			read = i
		} else if strings.Contains(step.Run, "REPLAY_SHARD=") {
			t.Errorf("a step of test-replay sets a REPLAY_SHARD of its own:\n%s", step.Run)
		}

		if strings.Contains(step.Run, "go test -race ") {
			raced = i
		}

		if own, ok := step.Env["REPLAY_SHARD"]; ok {
			t.Errorf("a step of test-replay has a REPLAY_SHARD of its own: %s", own)
		}
	}

	if read < 0 || read >= raced {
		t.Errorf("test-replay reads its pattern from scripts/race-shards.sh in step %d and races in step %d", read, raced)
	}

	if own, ok := workflow.Jobs["test-replay"].Env["REPLAY_SHARD"]; ok {
		t.Errorf("test-replay sets a REPLAY_SHARD of its own: %s", own)
	}
}

// THE TOOLS ARE INSTALLED AT THE PINS, each read from .github/tool-versions.env,
// and trivy under GOEXPERIMENT=jsonv2, which Go 1.26 needs to build it.
func TestToolsInstallsEveryToolAtItsPin(t *testing.T) {
	t.Parallel()

	v := toolVersions(t)
	root := gateFixture(t, []string{"tools.sh"}, true, map[string]string{
		"bin/go": "#!/bin/sh\nprintf 'GOEXPERIMENT=%s' \"${GOEXPERIMENT-}\"\n" + recordArgv + "\n",
	})

	out, err := gateCommand(t, root, "scripts/gates/tools.sh").CombinedOutput()
	if err != nil {
		t.Fatalf("gates/tools.sh: %v (%s)", err, out)
	}

	want := strings.Join([]string{
		"GOEXPERIMENT=" + argv("install", "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@"+v["GOLANGCI_VERSION"]),
		"GOEXPERIMENT=" + argv("install", "github.com/goreleaser/goreleaser/v2@"+v["GORELEASER_VERSION"]),
		"GOEXPERIMENT=" + argv("install", "github.com/sqlc-dev/sqlc/cmd/sqlc@"+v["SQLC_VERSION"]),
		"GOEXPERIMENT=" + argv("install", "github.com/terraform-linters/tflint@"+v["TFLINT_VERSION"]),
		"GOEXPERIMENT=jsonv2" + argv("install", "github.com/aquasecurity/trivy/cmd/trivy@"+v["TRIVY_VERSION"]),
	}, "\n") + "\n"
	if string(out) != want {
		t.Errorf("gates/tools.sh ran\n%s\nwant\n%s", out, want)
	}
}

// A CHECKOUT WITH NO PIN FILE IS REFUSED, not run with whatever tools are on PATH.
func TestAGateRefusesACheckoutWithNoPinFile(t *testing.T) {
	t.Parallel()

	root := gateFixture(t, []string{"test.sh"}, false, map[string]string{
		"bin/go": "#!/bin/sh\necho the suite ran\n",
	})

	out, err := gateCommand(t, root, "scripts/gates/test.sh").CombinedOutput()

	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.ExitCode() != 2 || !strings.Contains(string(out), ".github/tool-versions.env is missing") ||
		strings.Contains(string(out), "the suite ran") {
		t.Errorf("a gate in a checkout with no pin file = %v, %q; want exit 2 naming the file, and nothing run", err, out)
	}
}

// THE FULL GATE RUNS ITS STEPS, IN ITS ORDER, AND STOPS AT THE FIRST THAT FAILS:
// no-mutants first, because an interrupted mutation run leaves a mutant every
// later step would pass, and the rest as CI runs them one by one. CI never runs
// check-steps.sh, so this is what holds it. Every step is a stand-in that records
// its name and fails when FAIL names it.
func TestTheFullGateRunsItsStepsInOrderAndStopsAtAFailure(t *testing.T) {
	t.Parallel()

	stand := func(name string) string {
		return "#!/bin/sh\n{ printf %s " + name + "; " + recordArgv + "; } >> \"$STEPS\"\n[ \"${FAIL-}\" != " + name + " ]\n"
	}
	executables := map[string]string{
		"scripts/check-no-mutants.py":     "import os\nopen(os.environ['STEPS'], 'a').write('no-mutants\\n')\n",
		"bin/go":                          stand("go"),
		"scripts/check-module-sources.sh": stand("module-sources"),
	}

	for _, step := range []string{"build", "fmt-check", "lint", "lint-custom", "test", "lambda-test"} {
		executables["scripts/gates/"+step+".sh"] = stand(step)
	}

	all := []string{"no-mutants", "build", "go" + argv("vet", "./..."), "fmt-check", "lint", "lint-custom", "test", "lambda-test",
		"module-sources"}

	for _, tc := range []struct {
		fail string
		want []string
	}{
		{"", all},
		{"lint", all[:5]},
	} {
		root := gateFixture(t, []string{"check-steps.sh"}, true, executables)
		steps := filepath.Join(t.TempDir(), "steps")

		out, err := gateCommand(t, root, "scripts/gates/check-steps.sh", "STEPS="+steps, "FAIL="+tc.fail).CombinedOutput()
		if (err != nil) != (tc.fail != "") {
			t.Errorf("FAIL=%q: check-steps.sh = %v (%s)", tc.fail, err, out)
		}

		var got []string

		for line := range strings.SplitSeq(strings.TrimSpace(readFile(t, steps)), "\n") {
			got = append(got, strings.TrimSpace(line))
		}

		if !slices.Equal(got, tc.want) {
			t.Errorf("FAIL=%q: check-steps.sh ran %q, want %q", tc.fail, got, tc.want)
		}
	}
}

// THE LINTER RUNS FOR THE OTHER PLATFORM AS WELL AS THE HOST, because a linter sees
// only the files it would compile: linux/amd64 after a Mac's own pass, darwin/arm64
// after the shared Linux host's, as premerge.sh runs it there. CI's lint job runs the
// action rather than lint.sh, so this is what holds the second pass. Every pass runs
// and the gate fails if any did; all run under `nice -n 10` locally and under none in
// CI. A checkout path holding glob syntax is refused before any runs.
func TestTheLintGateLintsForTheHostAndTheOtherPlatform(t *testing.T) {
	t.Parallel()

	lint := map[string]string{
		"bin/golangci-lint": "#!/bin/sh\nprintf 'niced=%s GOOS=%s GOARCH=%s' \"${BILLET_NICED-}\" \"${GOOS-}\" \"${GOARCH-}\"\n" +
			recordArgv + "\n[ \"${FAIL_GOOS-}\" != \"${GOOS-host}\" ]\n",
		"bin/nice": niceStandIn,
	}
	pass := argv("run", "--timeout=15m", "--allow-serial-runners")

	for _, tc := range []struct{ env, niced string }{{"CI=true", ""}, {"CI=", "yes"}} {
		root := gateFixture(t, []string{"lint.sh"}, true, lint)

		env := []string{}
		if tc.env != "CI=" {
			env = append(env, tc.env)
		}

		out, err := gateCommand(t, root, "scripts/gates/lint.sh", env...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: gates/lint.sh: %v (%s)", tc.env, err, out)
		}

		want := "niced=" + tc.niced + " GOOS= GOARCH=" + pass + "\n"
		for _, p := range []string{"darwin/arm64", "linux/amd64"} {
			if p != runtime.GOOS+"/"+runtime.GOARCH {
				goos, goarch, _ := strings.Cut(p, "/")
				want += "niced=" + tc.niced + " GOOS=" + goos + " GOARCH=" + goarch + pass + "\n"
			}
		}

		if string(out) != want {
			t.Errorf("%s: gates/lint.sh ran\n%s\nwant\n%s", tc.env, out, want)
		}
	}

	// A FAILED FIRST PASS LEAVES THE OTHERS TO RUN, and a failed last pass fails the gate
	// as surely as a first.
	passes := 1
	for _, p := range []string{"darwin/arm64", "linux/amd64"} {
		if p != runtime.GOOS+"/"+runtime.GOARCH {
			passes++
		}
	}

	lastOS, _, _ := strings.Cut(map[bool]string{true: "linux/amd64", false: "darwin/arm64"}[runtime.GOOS == "darwin"], "/")

	for _, failing := range []string{"host", lastOS} {
		root := gateFixture(t, []string{"lint.sh"}, true, lint)

		out, err := gateCommand(t, root, "scripts/gates/lint.sh", "CI=true", "FAIL_GOOS="+failing).CombinedOutput()

		exit, ok := errors.AsType[*exec.ExitError](err)
		if !ok || exit.ExitCode() != 1 || strings.Count(string(out), "niced=") != passes {
			t.Errorf("gates/lint.sh with its %s pass failing = %v, %q; want exit 1 after all %d passes", failing, err,
				out, passes)
		}
	}

	globbed := filepath.Join(t.TempDir(), "billet[2]")
	gateFixtureAt(t, globbed, []string{"lint.sh"}, true, lint)

	out, err := gateCommand(t, globbed, "scripts/gates/lint.sh", "CI=true").CombinedOutput()

	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.ExitCode() != 1 || !strings.Contains(string(out), "glob syntax") || strings.Contains(string(out), "niced=") {
		t.Errorf("gates/lint.sh under %s = %v, %q; want exit 1 naming the glob, and no lint run", globbed, err, out)
	}
}

// EVERY GATE BUILDS AS BILLET SHIPS, WITHOUT CGO, and the race suite alone turns it on (#2025):
// env.sh exports CGO_ENABLED=0 to whatever a gate runs, test.sh hands go CGO_ENABLED=1 for its
// -race build, and CI's workflow sets the same default, each race step turning it on alone.
func TestEveryGateBuildsWithoutCgoButTheRaceSuite(t *testing.T) {
	t.Parallel()

	const reportCgo = "#!/bin/sh\nprintf 'cgo=%s\\n' \"${CGO_ENABLED-unset}\"\n"

	for gate, want := range map[string]string{"bench.sh": "cgo=0", "test.sh": "cgo=1"} {
		root := gateFixture(t, []string{gate}, true, map[string]string{"bin/go": reportCgo, "bin/nice": niceStandIn})

		out, err := gateCommand(t, root, "scripts/gates/"+gate, "CGO_ENABLED=1", "NICE=", "COVERPROFILE=c.out").CombinedOutput()
		if err != nil {
			t.Fatalf("gates/%s: %v (%s)", gate, err, out)
		}

		if got := strings.TrimSpace(string(out)); !strings.HasPrefix(got, want) {
			t.Errorf("gates/%s ran go with %q, want %s", gate, got, want)
		}
	}

	var workflow struct {
		Env  map[string]string `yaml:"env"`
		Jobs map[string]struct {
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readFile(t, filepath.Join("..", ".github", "workflows", "ci.yml"))), &workflow); err != nil {
		t.Fatal(err)
	}

	if workflow.Env["CGO_ENABLED"] != "0" {
		t.Errorf("ci.yml's workflow env sets CGO_ENABLED to %q, want 0", workflow.Env["CGO_ENABLED"])
	}

	races := 0

	for name, job := range workflow.Jobs {
		for _, step := range job.Steps {
			for line := range strings.SplitSeq(step.Run, "\n") {
				// ledger-postgres-tests.sh hands its flags to go test (#2414).
				before, _, ok := strings.Cut(strings.Replace(strings.TrimSpace(line),
					"scripts/ledger-postgres-tests.sh -race ", "go test -race ", 1), "go test -race ")
				if !ok {
					continue
				}

				races++

				if before != "CGO_ENABLED=1 " {
					t.Errorf("ci.yml's %s job runs `go test -race` without CGO_ENABLED=1 before it: %s", name,
						strings.TrimSpace(line))
				}
			}
		}
	}

	if races < 6 {
		t.Errorf("ci.yml runs %d `go test -race` lines, want the 6 this test was written against", races)
	}
}
