package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// THE PRE-MERGE GATE IS EXECUTED IN A TREE OF ITS OWN, as the other gates are: its
// steps are stand-ins that record their names in STEPS, the verify stand-in records
// the base it was given and what git says changed against it, and the tree's base
// commit is fetched from a repository of the test's own (PREMERGE_REMOTE), never
// from GitHub. Only git and the lock script are real.

// premergeStand is a stand-in step: it records its name and its arguments, and
// fails when FAIL names it.
func premergeStand(name string) string {
	return "#!/bin/sh\n{ printf %s " + name + "; " + recordArgv + "; } >> \"$STEPS\"\n[ \"${FAIL-}\" != " + name + " ]\n"
}

// premergeVerify is the verify-changed.sh stand-in: it records the base it was handed,
// whether the gate's lock was held while it ran, and the paths git says differ from
// the base, tracked and untracked, as the real one reads them; and, in HEAVY_RECORD
// where it is set, the lock and the wait it was handed for the timing-sensitive
// packages.
const premergeVerify = `#!/bin/sh
held=no
if command -v flock >/dev/null 2>&1; then
	flock -n -E 75 "$PROBE_LOCK" true; [ $? -eq 75 ] && held=yes
else
	lockf -k -t 0 "$PROBE_LOCK" true; [ $? -eq 75 ] && held=yes
fi
b=$(git merge-base "$VERIFY_BASE" HEAD) || { echo "verify: no merge base with HEAD" >> "$STEPS"; exit 2; }
[ -z "${APP_LOG-}" ] || printf 'node=%s require=%s\n' "$(node --version 2>/dev/null)" "${VERIFY_REQUIRE_APP-}" >> "$APP_LOG"
cache=none
[ -d "${GOLANGCI_LINT_CACHE-}" ] && cache=private && printf '%s\n' "$GOLANGCI_LINT_CACHE" > "$STEPS.cache"
[ -z "${HEAVY_RECORD-}" ] || printf 'heavy=%s wait=%s\n' "${VERIFY_HEAVY_LOCK-}" "${VERIFY_HEAVY_WAIT-}" > "$HEAVY_RECORD"
{
	printf 'verify base=%s held=%s inherited=%s%s cache=%s changed=' "$VERIFY_BASE" "$held" "${PREMERGE_LOCKED-}" \
		"${PREMERGE_MARK-}" "$cache"
	{ git diff --name-only --no-renames "$b"; git ls-files --others --exclude-standard; } | LC_ALL=C sort | tr '\n' ' '
	echo
} >> "$STEPS"
[ "${FAIL-}" != verify ]
`

// premergeTools are the stand-ins on PATH: go records its arguments; golangci-lint
// answers its version as the pin says (FAKE_GOLANGCI_PIN in its place), and sqlc
// as its pin says (FAKE_SQLC_PIN in its place) and records a diff.
func premergeTools() map[string]string {
	return map[string]string{
		"bin/go": premergeStand("go"),
		"bin/golangci-lint": "#!/bin/sh\n[ \"$1\" = version ] && { echo \"golangci-lint has version " +
			"${FAKE_GOLANGCI_PIN:-${GOLANGCI_VERSION#v}} built with go\"; exit 0; }\n" + premergeStand("golangci-lint"),
		"bin/sqlc": "#!/bin/sh\n[ \"$1\" = version ] && { echo \"${FAKE_SQLC_PIN:-$SQLC_VERSION}\"; exit 0; }\n" +
			premergeStand("sqlc"),
		"bin/df": premergeDF,
		// ansible-playbook says its version as the collection's pin says (FAKE_ANSIBLE_PIN
		// in its place), and fails where FAKE_ANSIBLE_FAIL is set.
		"bin/ansible-playbook": "#!/bin/sh\n[ -z \"${FAKE_ANSIBLE_FAIL-}\" ] || exit 1\n[ \"$1\" = --version ] && " +
			"{ echo \"ansible-playbook [core ${FAKE_ANSIBLE_PIN:-2.21.2}]\"; echo '  config file = None'; exit 0; }\nexit 1\n",
		// sudo answers -n true, and fails where FAKE_SUDO_FAIL is set.
		"bin/sudo": "#!/bin/sh\n[ -z \"${FAKE_SUDO_FAIL-}\" ] || exit 1\n[ \"$*\" = \"-n true\" ]\n",
		// find fails a removal where FAKE_FIND_FAIL is set, and is the host's otherwise.
		"bin/find": "#!/bin/sh\ncase \" $* \" in *\" -delete \"*) [ -z \"${FAKE_FIND_FAIL-}\" ] || exit 1 ;; esac\n" +
			"exec /usr/bin/find \"$@\"\n",
	}
}

// premergeDF is df -Pk -- GOCACHE: the nth of FAKE_FREE_GIB's words on its nth read,
// the last for every read after (plenty when unset), on a device whose name holds a
// space; a failure where FAKE_DF_FAIL is set, on every read after the first where
// FAKE_DF_FAIL_AFTER is, and when it is asked of anything but the cache. Each read it
// answers, or fails after the first, is a line of FAKE_DF_LOG.
const premergeDF = `#!/bin/sh
[ -z "${FAKE_DF_FAIL-}" ] || exit 1
if [ "$#" -ne 3 ] || [ "$1" != -Pk ] || [ "$2" != -- ] || [ ! "$3" -ef "$GOCACHE" ]; then
	echo "df: asked $* of a cache at $GOCACHE" >&2
	exit 1
fi
[ -z "${FAKE_DF_LOG-}" ] || echo read >> "$FAKE_DF_LOG"
n=0
[ -f "$STEPS.df" ] && n=$(cat "$STEPS.df")
n=$((n + 1))
echo "$n" > "$STEPS.df"
[ "$n" -lt 2 ] || [ -z "${FAKE_DF_FAIL_AFTER-}" ] || exit 1
set -- ${FAKE_FREE_GIB:-999999}
if [ "$n" -le "$#" ]; then shift $((n - 1)); else shift $(($# - 1)); fi
echo "Filesystem 1024-blocks Used Available Capacity Mounted on"
echo "fake disk 1000000000 1 $(($1 * 1048576)) 1% /"
`

// premergeFixture is a tree holding premerge.sh, env.sh, the lock script, the pins and a
// stand-in for every step, committed as BASE in a repository of its own that the
// tree can fetch from by file://, and then left without .git, as an rsync leaves it.
// Each of before changes the tree before BASE is committed. It answers the tree, the
// remote's URL and BASE.
func premergeFixture(t *testing.T, before ...func(root string)) (root, remote, base string) {
	t.Helper()

	executables := premergeTools()
	executables["scripts/verify-changed.sh"] = premergeVerify
	executables["scripts/check-no-mutants.py"] = "import os\nopen(os.environ['STEPS'], 'a').write('no-mutants\\n')\n"
	executables["scripts/check-retirement-shards.py"] = "import os\nopen(os.environ['STEPS'], 'a').write('shards\\n')\n"
	executables["scripts/gates/scenario.sh"] = premergeScenario

	for _, step := range []string{"fmt-check", "build", "cross", "lint", "lint-custom", "docs"} {
		executables["scripts/gates/"+step+".sh"] = premergeStand(step)
	}

	root = gateFixture(t, []string{"premerge.sh"}, true, executables)
	hookWrite(t, root, "a.txt", "one\n")
	hookWrite(t, root, "gone.txt", "going\n")
	hookWrite(t, root, "docs/index.rst", "Fixture\n=======\n")
	hookWrite(t, root, "ansible_collections/junioryono/billet/tests/ansible-core-version", "2.21.2\n")
	hookWrite(t, root, "ansible_collections/junioryono/billet/tests/ansible-posix-version", "2.2.2\n")

	for _, f := range before {
		f(root)
	}

	hookGit(t, root, "init", "-q", "-b", "main")
	hookGit(t, root, "config", "user.email", "test@example.com")
	hookGit(t, root, "config", "user.name", "test")
	hookGit(t, root, "config", "commit.gpgsign", "false")
	hookGit(t, root, "add", ".")
	hookGit(t, root, "commit", "-q", "-m", "base")
	// A RELEASE TAG ON THE BASE, as scripts/release-ref.sh reads them, and the major
	// version's tag, which every release moves (cut-release.yml).
	hookGit(t, root, "tag", "-a", "v0.1.0", "-m", "Release v0.1.0")
	hookGit(t, root, "tag", "-a", "v0", "-m", "v0")

	base = strings.TrimSpace(gitOut(t, root, "rev-parse", "HEAD"))

	bare := filepath.Join(t.TempDir(), "remote.git")
	hookGit(t, root, "clone", "-q", "--bare", root, bare)
	hookGit(t, bare, "config", "uploadpack.allowAnySHA1InWant", "true")

	if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
		t.Fatal(err)
	}

	return root, "file://" + bare, base
}

// runPremerge runs the gate in root against base, and answers its exit status, its
// output and the steps it recorded, one a line.
func runPremerge(t *testing.T, root, remote string, args []string, extra ...string) (int, string, []string) {
	t.Helper()

	// THE LOCK THE RUN MUST HOLD, which the verify stand-in probes: the first of two gate
	// slots of the test's own where flock is, and the machine's shared gate lock, under
	// the case's own cache, where it is not.
	locks := t.TempDir()
	slots := filepath.Join(locks, "slot.1") + " " + filepath.Join(locks, "slot.2")
	probe := filepath.Join(locks, "slot.1")
	cache := filepath.Join(t.TempDir(), "cache")

	if !lookPath("flock") {
		probe = filepath.Join(cache, "dev-gate.lock")
	}

	steps := filepath.Join(t.TempDir(), "steps")

	// ANSIBLE.POSIX AT ITS PIN, where the run is told to look.
	collections := t.TempDir()
	hookWrite(t, collections, "ansible_collections/ansible/posix/MANIFEST.json",
		`{"collection_info": {"namespace": "ansible", "name": "posix", "version": "2.2.2"}}`)

	env := append([]string{"STEPS=" + steps, "PREMERGE_REMOTE=" + remote, "PREMERGE_SLOTS=" + slots,
		"PREMERGE_ANSIBLE_COLLECTIONS=" + filepath.Join(t.TempDir(), "none") + ":" + collections,
		"PREMERGE_HEAVY_LOCK=" + filepath.Join(locks, "heavy.lock"),
		"PROBE_LOCK=" + probe, "XDG_CACHE_HOME=" + cache, "CI=true", "GOCACHE=" + filepath.Join(cache, "go-build"),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}, extra...)

	cmd := gateCommand(t, root, "scripts/gates/premerge.sh", env...)
	cmd.Args = append(cmd.Args, args...)

	out, err := cmd.CombinedOutput()

	code := 0
	if err != nil {
		exit, ok := errors.AsType[*exec.ExitError](err)
		if !ok {
			t.Fatalf("premerge.sh: %v (%s)", err, out)
		}

		code = exit.ExitCode()
	}

	var recorded []string

	if body, err := os.ReadFile(steps); err == nil {
		for line := range strings.SplitSeq(strings.TrimSpace(string(body)), "\n") {
			recorded = append(recorded, strings.TrimSpace(line))
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	// THE RUN'S OWN LINT CACHE GOES WITH IT.
	if path, err := os.ReadFile(steps + ".cache"); err == nil {
		if _, err := os.Stat(strings.TrimSpace(string(path))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the run's golangci-lint cache %s is still there after it (%v)", strings.TrimSpace(string(path)), err)
		}
	}

	return code, string(out), recorded
}

// premergeSteps is every step the gate runs, in its order, for a change verify sees
// as changed: docs is the last, and only when docs/ changed.
func premergeSteps(base, changed string, docs bool, collection collectionChecks) []string {
	steps := []string{
		"no-mutants", "fmt-check", "build", "cross",
		"go" + argv("vet", "./..."), "go" + argv("vet", "./..."),
		"go" + argv("mod", "tidy", "-diff"),
		"verify base=" + base + " held=yes inherited= cache=private changed=" + changed,
		"lint", "sqlc" + argv("diff"), "lint-custom",
		"go" + argv("test", "-count=1", "-run", "^(TestEverySkillSentenceIsKeptOrDroppedWithAReason|TestEverySkillFollowsTheRepositoryRules|"+
			"TestTheSkillRulesRefuseWhatTheyDescribe|TestTheRepositorysReadersAreSelected|"+
			"TestADirectoryReadCrossingANestedPackageIsARead|TestEveryDeclaredReaderExists)$", "./scripts"),
		"go" + argv("test", "-count=1", "-run", "^(TestTheCLIReferenceMatchesTheCommands|TestEveryDocumentedCommandDispatchesToItsFlagSet)$",
			"./cmd/billet"),
	}

	if docs {
		steps = append(steps, "docs")
	}

	if collection >= shardsOnly {
		steps = append(steps, "shards")
	}

	if collection >= everyCheck {
		for _, scenario := range []string{"retirement-node-shape", "unit-parity", "fetch-retry-check",
			"ledger-mount-render", "postgres-profile"} {
			steps = append(steps, "scenario"+argv(scenario))
		}
	}

	if collection == hostRoleShards {
		for _, shard := range []string{"parity-basic", "parity-negative", "parity-network", "resume"} {
			steps = append(steps, "scenario shard="+shard+" heavy=yes"+argv("converge-guard-check"))
		}

		steps = append(steps, "scenario"+argv("host-upgrade-order"))
	}

	return steps
}

// premergeScenario is the scenario.sh stand-in: it records its arguments, and for a
// retirement shard the shard and whether the run's heavy lock was held while it ran;
// it fails where FAIL is scenario, and for the shard FAIL_SHARD names.
const premergeScenario = `#!/bin/sh
shard=
if [ -n "${BILLET_RETIREMENT_SHARD-}" ]; then
	held=no
	if command -v flock >/dev/null 2>&1; then
		flock -n -E 75 "$PREMERGE_HEAVY_LOCK" true; [ $? -eq 75 ] && held=yes
	else
		held=yes
	fi
	shard=" shard=$BILLET_RETIREMENT_SHARD heavy=$held"
	[ "${BILLET_GATE_ONLY-}" = retirement ] && [ "${BILLET_GATE_SKIP-}" = retirement-request ] &&
		[ "${BILLET_GATE_REQUIRE_ROOT-}" = 1 ] && [ -d "$(dirname "${BILLET_RETIREMENT_REPORT:-/nonexistent/x}")" ] || shard="$shard env=wrong"
fi
line="scenario$shard$(for a; do printf ' [%s]' "$a"; done)"
printf '%s\n' "$line" >> "$STEPS"
[ "${FAIL-}" != scenario ] && { [ -z "${FAIL_SHARD-}" ] || [ "$FAIL_SHARD" != "${BILLET_RETIREMENT_SHARD-}" ]; }
`

// collectionChecks is which of the Ansible collection's checks a run makes: none, the
// retirement shards alone (ansible-core off its pin), every static one, or those and
// the host role's host-lifecycle shards.
type collectionChecks int

const (
	noCheck collectionChecks = iota
	shardsOnly
	everyCheck
	hostRoleShards
)

// A TREE RSYNC'D WITHOUT .git GETS A REPOSITORY OF THE GATE'S OWN, its HEAD and index
// the base fetched with its history and its working tree untouched, so what verify sees changed
// is exactly what the tree holds beyond the base; every step runs, in order, under
// the lock; and a second run against another base moves that repository to it.
func TestThePreMergeGateChecksATreeWithoutGitAgainstItsBase(t *testing.T) {
	t.Parallel()
	requireLockTool(t)

	root, remote, base := premergeFixture(t)
	hookWrite(t, root, "a.txt", "two\n")
	hookWrite(t, root, "new.txt", "new\n")

	if err := os.Remove(filepath.Join(root, "gone.txt")); err != nil {
		t.Fatal(err)
	}

	code, out, steps := runPremerge(t, root, remote, []string{base})
	if code != 0 {
		t.Fatalf("premerge.sh exited %d\n%s", code, out)
	}

	if want := premergeSteps(base, "a.txt gone.txt new.txt", false, noCheck); !slices.Equal(steps, want) {
		t.Errorf("premerge.sh ran\n%q\nwant\n%q\n%s", steps, want, out)
	}

	if body := readFile(t, filepath.Join(root, "a.txt")); body != "two\n" {
		t.Errorf("the working tree was changed: a.txt holds %q", body)
	}

	if _, err := os.Stat(filepath.Join(root, ".git", "billet-premerge")); err != nil {
		t.Errorf("the gate's repository carries no mark of its own: %v", err)
	}

	// THE BASE'S WHOLE HISTORY AND ITS RELEASE TAGS, as CI's checkout has them, which
	// scripts/release-ref.sh needs: never a shallow clone.
	if shallow := strings.TrimSpace(gitOut(t, root, "rev-parse", "--is-shallow-repository")); shallow != "false" {
		t.Errorf("the gate's repository is shallow (%s), which scripts/release-ref.sh refuses", shallow)
	}

	if tag := strings.TrimSpace(gitOut(t, root, "rev-parse", "v0.1.0^{commit}")); tag != base {
		t.Errorf("the gate's repository holds the release tag v0.1.0 at %q, want the base %s", tag, base)
	}

	// A DOCS CHANGE BUILDS THE DOCS, and a new base moves the gate's own repository:
	// against a base holding the tree's a.txt, a.txt is no change.
	bare := strings.TrimPrefix(remote, "file://")
	work := filepath.Join(t.TempDir(), "work")
	hookGit(t, filepath.Dir(work), "clone", "-q", bare, work)
	hookGit(t, work, "config", "user.email", "test@example.com")
	hookGit(t, work, "config", "user.name", "test")
	hookGit(t, work, "config", "commit.gpgsign", "false")
	hookWrite(t, work, "a.txt", "two\n")
	hookGit(t, work, "commit", "-q", "-am", "next")
	hookGit(t, work, "push", "-q", "origin", "HEAD:main")
	next := strings.TrimSpace(gitOut(t, work, "rev-parse", "HEAD"))
	hookWrite(t, root, "docs/index.rst", "Fixture\n=======\n\nMore.\n")

	// v0 MOVED UPSTREAM, as every release moves it: a fetch that may not move a tag the
	// gate's repository holds would fail every run after one.
	hookGit(t, work, "tag", "-f", "-a", "v0", "-m", "v0", "HEAD")
	hookGit(t, work, "push", "-q", "-f", "origin", "refs/tags/v0")

	code, out, steps = runPremerge(t, root, remote, []string{next})
	if code != 0 {
		t.Fatalf("premerge.sh against the next base exited %d\n%s", code, out)
	}

	if moved := strings.TrimSpace(gitOut(t, root, "rev-parse", "v0^{commit}")); moved != next {
		t.Errorf("the gate's repository holds v0 at %s, want it moved to %s as upstream moved it", moved, next)
	}

	if want := premergeSteps(next, "docs/index.rst gone.txt new.txt", true, noCheck); !slices.Equal(steps, want) {
		t.Errorf("premerge.sh against the next base ran\n%q\nwant\n%q\n%s", steps, want, out)
	}

	// MAIN'S TIP IS THE BASE HERE, so nothing is said of it; against the older base,
	// main's tip is named, at the start and at the end.
	if strings.Contains(out, "main's tip") {
		t.Errorf("a run against main's tip said it was behind it:\n%s", out)
	}

	code, out, _ = runPremerge(t, root, remote, []string{base})
	if code != 0 || strings.Count(out, base+" is not main's tip ("+next+")") != 2 {
		t.Errorf("a run against a base behind main gave exit %d, saying\n%s\nwant main's tip %s named twice", code, out, next)
	}

	// ITS OWN BRANCH AT THE BASE, as the run left it.
	if head, ref := strings.TrimSpace(gitOut(t, root, "rev-parse", "HEAD")),
		strings.TrimSpace(gitOut(t, root, "symbolic-ref", "HEAD")); head != base || ref != "refs/heads/premerge" {
		t.Errorf("the gate's repository is at %s on %s, want %s on refs/heads/premerge", head, ref, base)
	}
}

// A BUSY GATE SLOT IS PASSED OVER, never waited for while another is free, and the run
// holds the slot it took for as long as it runs. Linux alone: the slots are flock's.
func TestThePreMergeGateTakesAFreeGateSlot(t *testing.T) {
	t.Parallel()

	if !lookPath("flock") {
		t.Skip("gate slots are taken with flock, which this host does not have")
	}

	root, remote, base := premergeFixture(t)
	locks := t.TempDir()
	first, second := filepath.Join(locks, "slot.1"), filepath.Join(locks, "slot.2")

	// THE FIRST SLOT HELD BY ANOTHER RUN for the length of this one.
	holder := exec.CommandContext(holderContext(t), "flock", first, "sleep", "600")
	inGroup(holder)

	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}

	// ENDED BY THE TEST, never on its own: a holder that let go early would leave the
	// first slot free, and the case would prove nothing.
	t.Cleanup(func() {
		if err := syscall.Kill(-holder.Process.Pid, syscall.SIGKILL); err != nil {
			t.Errorf("end the first slot's holder: %v", err)
		}

		if err := holder.Wait(); err == nil {
			t.Error("the first slot's holder ended on its own before the test ended it")
		}
	})

	for deadline := time.Now().Add(10 * time.Second); !lockHeld(t, first); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first slot's holder took no lock within 10s")
		}
	}

	code, out, steps := runPremerge(t, root, remote, []string{base}, "PREMERGE_SLOTS="+first+" "+second,
		"PROBE_LOCK="+second)
	if code != 0 {
		t.Fatalf("premerge.sh with its first slot busy exited %d\n%s", code, out)
	}

	if want := premergeSteps(base, "", false, noCheck); !slices.Equal(steps, want) {
		t.Errorf("premerge.sh with its first slot busy ran\n%q\nwant\n%q\n%s", steps, want, out)
	}

	// EVERY SLOT BUSY PAST PREMERGE_WAIT is exit 2, with nothing run; and a wait that is
	// not a number of seconds is refused before any slot is asked.
	busy := exec.CommandContext(holderContext(t), "flock", second, "sleep", "600")
	inGroup(busy)

	if err := busy.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := syscall.Kill(-busy.Process.Pid, syscall.SIGKILL); err != nil {
			t.Errorf("end the second slot's holder: %v", err)
		}

		if err := busy.Wait(); err == nil {
			t.Error("the second slot's holder ended on its own before the test ended it")
		}
	})

	for deadline := time.Now().Add(10 * time.Second); !lockHeld(t, second); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the second slot's holder took no lock within 10s")
		}
	}

	for wait, says := range map[string]string{"0": "was busy for 0 s", "x": "PREMERGE_WAIT is a number of seconds"} {
		code, out, steps = runPremerge(t, root, remote, []string{base}, "PREMERGE_SLOTS="+first+" "+second,
			"PROBE_LOCK="+second, "PREMERGE_WAIT="+wait)
		if code != 2 || !strings.Contains(out, says) || len(steps) > 0 {
			t.Errorf("PREMERGE_WAIT=%s with every slot busy gave exit %d, steps %q, want 2 saying %q and nothing run\n%s",
				wait, code, steps, says, out)
		}
	}
}

// A REPOSITORY OF THE GATE'S OWN LEFT HALF MADE, its mark and no more, as a run ended
// between the two leaves it, is finished by the next run, never refused.
func TestThePreMergeGateFinishesItsOwnHalfMadeRepository(t *testing.T) {
	t.Parallel()
	requireLockTool(t)

	root, remote, base := premergeFixture(t)

	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	hookWrite(t, root, ".git/billet-premerge", "")

	code, out, steps := runPremerge(t, root, remote, []string{base})
	if code != 0 {
		t.Fatalf("premerge.sh over its own half-made repository exited %d\n%s", code, out)
	}

	if want := premergeSteps(base, "", false, noCheck); !slices.Equal(steps, want) {
		t.Errorf("premerge.sh over its own half-made repository ran\n%q\nwant\n%q\n%s", steps, want, out)
	}
}

// A SHALLOW REPOSITORY OF THE GATE'S OWN, as a run before the whole history was fetched
// left one, is made whole, its base's parents readable, before anything is checked.
func TestThePreMergeGateMakesItsOwnShallowRepositoryWhole(t *testing.T) {
	t.Parallel()
	requireLockTool(t)

	root, remote, base := premergeFixture(t)

	work := filepath.Join(t.TempDir(), "work")
	hookGit(t, filepath.Dir(work), "clone", "-q", strings.TrimPrefix(remote, "file://"), work)
	hookGit(t, work, "config", "user.email", "test@example.com")
	hookGit(t, work, "config", "user.name", "test")
	hookGit(t, work, "config", "commit.gpgsign", "false")
	hookWrite(t, work, "a.txt", "two\n")
	hookGit(t, work, "commit", "-q", "-am", "next")
	hookGit(t, work, "push", "-q", "origin", "HEAD:main")
	next := strings.TrimSpace(gitOut(t, work, "rev-parse", "HEAD"))

	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	hookWrite(t, root, ".git/billet-premerge", "")
	hookGit(t, root, "init", "-q")
	hookGit(t, root, "fetch", "-q", "--depth=1", remote, next)

	if shallow := strings.TrimSpace(gitOut(t, root, "rev-parse", "--is-shallow-repository")); shallow != "true" {
		t.Fatalf("the setup left a repository that is not shallow (%s)", shallow)
	}

	code, out, _ := runPremerge(t, root, remote, []string{next})
	if code != 0 {
		t.Fatalf("premerge.sh over its own shallow repository exited %d\n%s", code, out)
	}

	if shallow := strings.TrimSpace(gitOut(t, root, "rev-parse", "--is-shallow-repository")); shallow != "false" {
		t.Errorf("the gate's repository is still shallow (%s) after its run", shallow)
	}

	if parent := strings.TrimSpace(gitOut(t, root, "rev-parse", next+"^")); parent != base {
		t.Errorf("the base's parent reads as %s, want %s", parent, base)
	}
}

// THE TIMING-SENSITIVE PACKAGES' LOCK IS HANDED TO VERIFY: the heavy lock and its
// wait, 1800 s unless PREMERGE_HEAVY_WAIT says otherwise; none where
// PREMERGE_HEAVY_LOCK is empty; and a wait that is no number of seconds is refused
// before anything runs.
func TestThePreMergeGateHandsVerifyTheHeavyLock(t *testing.T) {
	t.Parallel()

	root, remote, base := premergeFixture(t)
	lock := filepath.Join(t.TempDir(), "heavy.lock")

	for _, c := range []struct {
		name string
		env  []string
		want string
	}{
		{"the default wait", []string{"PREMERGE_HEAVY_LOCK=" + lock}, "heavy=" + lock + " wait=1800"},
		{"a wait of its own", []string{"PREMERGE_HEAVY_LOCK=" + lock, "PREMERGE_HEAVY_WAIT=60"}, "heavy=" + lock + " wait=60"},
		// A CALLER'S OWN VERIFY_HEAVY_LOCK never reaches verify past an empty one.
		{"no lock", []string{"PREMERGE_HEAVY_LOCK=", "PREMERGE_HEAVY_WAIT=60", "VERIFY_HEAVY_LOCK=" + lock,
			"VERIFY_HEAVY_WAIT=5"}, "heavy= wait="},
	} {
		record := filepath.Join(t.TempDir(), "heavy")

		code, out, steps := runPremerge(t, root, remote, []string{base}, append(c.env, "HEAVY_RECORD="+record)...)
		if code != 0 {
			t.Fatalf("%s: premerge.sh exited %d\n%s", c.name, code, out)
		}

		if want := premergeSteps(base, "", false, noCheck); !slices.Equal(steps, want) {
			t.Errorf("%s: premerge.sh ran\n%q\nwant\n%q\n%s", c.name, steps, want, out)
		}

		body, err := os.ReadFile(record)
		if err != nil {
			t.Fatalf("%s: verify recorded nothing of the heavy lock: %v\n%s", c.name, err, out)
		}

		if got := strings.TrimSpace(string(body)); got != c.want {
			t.Errorf("%s: verify was handed %q, want %q", c.name, got, c.want)
		}
	}

	code, out, steps := runPremerge(t, root, remote, []string{base}, "PREMERGE_HEAVY_LOCK="+lock, "PREMERGE_HEAVY_WAIT=soon")
	if code != 2 || !strings.Contains(out, "PREMERGE_HEAVY_WAIT is a number of seconds") || len(steps) > 0 {
		t.Errorf("PREMERGE_HEAVY_WAIT=soon gave exit %d, steps %q, want 2 saying so and nothing run\n%s", code, steps, out)
	}
}

// EVERY STEP RUNS AFTER ONE FAILED, and the run fails naming it; a tool at another
// version than its pin fails the run and its verdict is never asked.
func TestThePreMergeGateRunsEveryStepAndFailsOnAnyOne(t *testing.T) {
	t.Parallel()
	requireLockTool(t)

	root, remote, base := premergeFixture(t)

	code, out, steps := runPremerge(t, root, remote, []string{base}, "FAIL=build")
	if code != 1 || !strings.Contains(out, "FAILED against "+base) || !strings.Contains(out, "premerge:   build") {
		t.Errorf("a failed build gave exit %d\n%s", code, out)
	}

	if want := premergeSteps(base, "", false, noCheck); !slices.Equal(steps, want) {
		t.Errorf("after a failed build premerge.sh ran\n%q\nwant\n%q", steps, want)
	}

	// EACH TOOL OFF ITS PIN ALONE fails the run, and no verdict is asked of either.
	for _, off := range []string{"FAKE_GOLANGCI_PIN=0.0.1", "FAKE_SQLC_PIN=v0.0.1"} {
		code, out, steps = runPremerge(t, root, remote, []string{base}, off)
		if code != 1 || !strings.Contains(out, "is not the pinned") {
			t.Errorf("%s gave exit %d\n%s", off, code, out)
		}

		if slices.Contains(steps, "lint") || slices.Contains(steps, "sqlc"+argv("diff")) {
			t.Errorf("%s: a tool off its pin was still asked for its verdict: %q", off, steps)
		}
	}

	// A go install BUILD SAYS ITS VERSION WITH THE v, and is the pin all the same.
	code, out, steps = runPremerge(t, root, remote, []string{base},
		"FAKE_GOLANGCI_PIN="+toolVersions(t)["GOLANGCI_VERSION"])
	if code != 0 || !slices.Contains(steps, "lint") {
		t.Errorf("golangci-lint at its pin, said with the v, gave exit %d and ran %q\n%s", code, steps, out)
	}
}

// WHAT THE GATE CANNOT READ IS COULD-NOT-TELL, exit 2 with nothing run: no base, a
// base that is not a commit id, one it cannot fetch, a .git that is a worktree's file,
// and a repository it did not make that lacks the base, which it never changes.
func TestThePreMergeGateRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	requireLockTool(t)

	for name, tc := range map[string]struct {
		args  []string
		setup func(t *testing.T, root, remote, base string)
		says  string
	}{
		"no base":         {args: nil, says: "usage"},
		"a short base":    {args: []string{"abc123"}, says: "40 lowercase hex"},
		"an unknown base": {args: []string{strings.Repeat("ab", 20)}, says: "could not fetch"},
		"a worktree's .git file": {
			setup: func(t *testing.T, root, _, _ string) {
				t.Helper()
				hookWrite(t, root, ".git", "gitdir: /nowhere/worktrees/x\n")
			},
			says: "--exclude=.git",
		},
		"a foreign repository without the base": {
			setup: func(t *testing.T, root, _, _ string) {
				t.Helper()
				hookGit(t, root, "init", "-q", "-b", "main")
				hookGit(t, root, "config", "user.email", "test@example.com")
				hookGit(t, root, "config", "user.name", "test")
				hookGit(t, root, "config", "commit.gpgsign", "false")
				hookGit(t, root, "commit", "-q", "--allow-empty", "-m", "theirs")
			},
			says: "which this gate does not change",
		},
		// A SHALLOW REPOSITORY OF SOMEONE ELSE'S holding the base: it cannot answer what
		// CI's whole history does, and is not the gate's to deepen.
		"a foreign shallow repository with the base": {
			setup: func(t *testing.T, root, remote, base string) {
				t.Helper()
				hookGit(t, root, "init", "-q", "-b", "main")
				hookGit(t, root, "fetch", "-q", "--depth=1", remote, base)
				hookGit(t, root, "update-ref", "refs/heads/main", base)
			},
			says: "this checkout's repository is shallow",
		},
	} {
		root, remote, base := premergeFixture(t)

		args := tc.args
		if args == nil && name != "no base" {
			args = []string{base}
		}

		var head string

		if tc.setup != nil {
			tc.setup(t, root, remote, base)

			if _, err := os.Stat(filepath.Join(root, ".git", "HEAD")); err == nil {
				head = gitOut(t, root, "rev-parse", "HEAD")
			}
		}

		code, out, steps := runPremerge(t, root, remote, args)
		if code != 2 || !strings.Contains(out, tc.says) || len(steps) > 0 {
			t.Errorf("%s: exit %d, steps %q, want exit 2 saying %q and nothing run\n%s", name, code, steps, tc.says, out)
		}

		if head != "" {
			if now := gitOut(t, root, "rev-parse", "HEAD"); now != head {
				t.Errorf("%s: the gate moved a repository it did not make, from %s to %s", name, head, now)
			}

			if _, err := os.Stat(filepath.Join(root, ".git", "billet-premerge")); err == nil {
				t.Errorf("%s: the gate marked a repository it did not make as its own", name)
			}
		}
	}
}

// ROOM TO BUILD IN: under the trim threshold free where Go's build cache is, the
// cache's entries go, a day unused, then twelve hours, then six, stopping once there is
// room, and nothing else of it does, once within the hour; under the refusal
// threshold, after a removal or without one, or with free space or a cache it cannot
// read, nothing is checked (exit 2). With room, nothing is removed.
func TestThePreMergeGateMakesRoomBeforeItBuilds(t *testing.T) {
	t.Parallel()
	requireLockTool(t)

	hash := func(c string) string { return strings.Repeat(c, 64) }

	// EACH PATH, its age, and which pass of the removal takes it (0: none does).
	type entry struct {
		age  time.Duration
		pass int
	}

	entries := map[string]entry{
		"0a/" + hash("1") + "-a":            {30 * time.Hour, 1},
		"0a/" + hash("2") + "-d":            {14 * time.Hour, 2},
		"ff/" + hash("3") + "-a":            {7*time.Hour + 15*time.Minute, 3},
		"0a/" + hash("4") + "-d":            {6*time.Hour + 45*time.Minute, 0}, // used six hours ago, at most
		"0a/" + hash("5") + "-a":            {time.Hour, 0},
		"0a/notes-a":                        {30 * time.Hour, 0},
		"0a/" + hash("A") + "-a":            {30 * time.Hour, 0},
		"0a/" + hash("6") + "-a.tmp":        {30 * time.Hour, 0},
		"xy/" + hash("7") + "-a":            {30 * time.Hour, 0},
		"0a/deeper/" + hash("8") + "-a":     {30 * time.Hour, 0},
		"README":                            {30 * time.Hour, 0},
		"trim.txt":                          {30 * time.Hour, 0},
		"0a/" + hash("9") + "-d/executable": {30 * time.Hour, 0},
		"0a/" + hash("b") + "-d/":           {30 * time.Hour, 0}, // a directory, empty
	}

	for name, tc := range map[string]struct {
		env      []string
		cache    func(dir string) string
		stamped  bool
		noReadme bool
		code     int
		says     string
		passes   int
		reads    int
	}{
		"room": {code: 0, says: "every step passed", reads: 1},
		"just over the default trim threshold": {
			env: []string{"FAKE_FREE_GIB=61"}, code: 0, says: "every step passed",
			reads: 1,
		},
		"just under the default trim threshold": {
			env: []string{"FAKE_FREE_GIB=59"}, code: 0, says: "59 GiB free where Go's build cache is, 59 GiB before",
			passes: 3,
			reads:  5,
		},
		"room after a day's": {
			env: []string{"FAKE_FREE_GIB=10 70"}, code: 0, says: "removed 1 of its entries unused for 24 hours", passes: 1,
			reads: 3,
		},
		"room after twelve hours'": {
			env: []string{"FAKE_FREE_GIB=10 10 70"}, code: 0, says: "removed 1 of its entries unused for 12 hours",
			passes: 2,
			reads:  4,
		},
		"no room after six hours'": {
			env: []string{"FAKE_FREE_GIB=10 19"}, code: 2, says: "only 19 GiB is free where Go's build cache is", passes: 3,
			reads: 5,
		},
		"the caller's refusal threshold": {
			env: []string{"FAKE_FREE_GIB=10", "PREMERGE_REFUSE_BELOW_GIB=5"}, code: 0,
			says: "removed 1 of its entries unused for 6 hours", passes: 3,
			reads: 5,
		},
		"the caller's trim threshold, in base ten": {
			env: []string{"FAKE_FREE_GIB=5", "PREMERGE_TRIM_BELOW_GIB=08", "PREMERGE_REFUSE_BELOW_GIB=1"}, code: 0,
			says: "5 GiB free where Go's build cache is", passes: 3,
			reads: 5,
		},
		"no room and no removal asked": {
			env: []string{"FAKE_FREE_GIB=10", "PREMERGE_TRIM_BELOW_GIB=5"}, code: 2, says: "only 10 GiB is free",
			reads: 1,
		},
		"none free, as a full disk says it to root": {
			env: []string{"FAKE_FREE_GIB=-1 70"}, code: 0, says: "0 GiB free where Go's build cache is (", passes: 1,
			reads: 3,
		},
		"a removal that could not walk the cache": {
			env:  []string{"FAKE_FREE_GIB=10", "PREMERGE_REFUSE_BELOW_GIB=1", "FAKE_FIND_FAIL=1"},
			code: 0, says: "the removal of its entries unused for 6 hours did not finish",
			reads: 5,
		},
		"a removal within the hour": {
			env: []string{"FAKE_FREE_GIB=10 50"}, stamped: true, code: 0, says: "were removed within the hour",
			reads: 2,
		},
		"no README of Go's": {
			env: []string{"FAKE_FREE_GIB=10", "PREMERGE_REFUSE_BELOW_GIB=1"}, noReadme: true, code: 0,
			says:  "holds no README of Go's",
			reads: 2,
		},
		"a trailing slash through a link": {
			env: []string{"FAKE_FREE_GIB=10 70"},
			cache: func(dir string) string {
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(dir, link); err != nil {
					t.Fatal(err)
				}

				return link + "/"
			},
			code: 0, says: "removed 1 of its entries unused for 24 hours", passes: 1,
			reads: 3,
		},
		"free space unread": {env: []string{"FAKE_DF_FAIL=1"}, code: 2, says: "could not read how much is free", reads: 0},
		"free space unread after the removal": {
			env: []string{"FAKE_FREE_GIB=10", "FAKE_DF_FAIL_AFTER=1"}, code: 2, says: "after removing its old entries",
			passes: 1,
			reads:  3,
		},
		"a cache that is off": {
			cache: func(string) string { return "off" }, code: 2, says: "GOCACHE is off",
			reads: 0,
		},
		"a relative cache": {
			cache: func(string) string { return "go-build" }, code: 2, says: "not an absolute path",
			reads: 0,
		},
		"a threshold that is no number": {
			env: []string{"PREMERGE_TRIM_BELOW_GIB=1e3"}, code: 2, says: "at most five digits",
			reads: 0,
		},
	} {
		root, remote, base := premergeFixture(t)
		goCache := filepath.Join(t.TempDir(), "go-build")

		for path, e := range entries {
			if path == "README" && tc.noReadme {
				continue
			}

			if strings.HasSuffix(path, "/") {
				if err := os.MkdirAll(filepath.Join(goCache, path), 0o755); err != nil {
					t.Fatal(err)
				}
			} else {
				hookWrite(t, goCache, path, "x")
			}

			at := time.Now().Add(-e.age)
			if err := os.Chtimes(filepath.Join(goCache, path), at, at); err != nil {
				t.Fatal(err)
			}
		}

		if tc.stamped {
			hookWrite(t, goCache, "premerge-trim.stamp", "")
		}

		as := goCache
		if tc.cache != nil {
			as = tc.cache(goCache)
		}

		log := filepath.Join(t.TempDir(), "df.log")

		code, out, steps := runPremerge(t, root, remote, []string{base},
			append(tc.env, "GOCACHE="+as, "FAKE_DF_LOG="+log)...)
		if code != tc.code || !strings.Contains(out, tc.says) {
			t.Errorf("%s: exit %d, want %d saying %q\n%s", name, code, tc.code, tc.says, out)
		}

		if ran := len(steps) > 0; ran != (tc.code == 0) {
			t.Errorf("%s: exit %d ran %q", name, code, steps)
		}

		// ONCE, BEFORE THE SLOT: the run inside it reads nothing again.
		if body, err := os.ReadFile(log); strings.Count(string(body), "read") != tc.reads &&
			(tc.reads != 0 || !errors.Is(err, os.ErrNotExist)) {
			t.Errorf("%s: df was read %d times (%v), want %d", name, strings.Count(string(body), "read"), err, tc.reads)
		}

		// STAMPED AFTER A REMOVAL THAT WALKED THE CACHE, and only then.
		if _, err := os.Stat(filepath.Join(goCache, "premerge-trim.stamp")); (err == nil) != (tc.passes > 0 || tc.stamped) {
			t.Errorf("%s: the stamp is there: %v, want %v", name, err == nil, tc.passes > 0 || tc.stamped)
		}

		for path, e := range entries {
			if path == "README" && tc.noReadme {
				continue
			}

			want := e.pass > 0 && e.pass <= tc.passes

			switch _, err := os.Stat(filepath.Join(goCache, path)); {
			case want && !errors.Is(err, os.ErrNotExist):
				t.Errorf("%s: %s, unused past pass %d's age, is still there (%v)", name, path, e.pass, err)
			case !want && err != nil:
				t.Errorf("%s: %s should be there: %v", name, path, err)
			}
		}
	}
}

// THE COLLECTION'S CHECKS THAT CONVERGE NOTHING run when what they read changed: the
// collection, deploy/, ci.yml, or the scripts that run them; the retirement shards and
// three scenarios, after the docs; never when nothing of theirs changed, and never with
// an ansible-core other than the collection's pin, which fails the run.
func TestThePreMergeGateRunsTheCollectionsStaticChecks(t *testing.T) {
	t.Parallel()
	requireLockTool(t)

	for name, tc := range map[string]struct {
		path, env string
		pin       *string
		code      int
		runs      collectionChecks
		says      string
		// failure is the failure the run names when it fails, the pin's by default.
		failure string
	}{
		"a role's template":     {path: "ansible_collections/junioryono/billet/roles/host/templates/x.j2", runs: hostRoleShards},
		"a packaged unit":       {path: "deploy/billet-node.service", runs: everyCheck},
		"the workflow":          {path: ".github/workflows/ci.yml", runs: everyCheck},
		"the shards' script":    {path: "scripts/check-retirement-shards.py", runs: everyCheck},
		"the scenarios' runner": {path: "scripts/gates/scenario.sh", runs: everyCheck},
		"a retirement test":     {path: "internal/ops/host/serverretire_test.go", runs: everyCheck},
		"nothing of theirs":     {path: "internal/x.go", says: "nothing the Ansible collection's checks read changed"},
		"ansible-core off its pin": {path: "deploy/billet-node.service", env: "FAKE_ANSIBLE_PIN=2.20.0", code: 1,
			runs: shardsOnly, says: "ansible-core is not the collection's pinned 2.21.2 (ansible-playbook [core 2.20.0])"},
		"no ansible-core": {path: "deploy/billet-node.service", env: "FAKE_ANSIBLE_FAIL=1", code: 1, runs: shardsOnly,
			says: "ansible-core is not the collection's pinned 2.21.2 ()"},
		"a pin that cannot be read": {path: "ansible_collections/junioryono/billet/tests/ansible-core-version", pin: new(""),
			code: 1, runs: shardsOnly,
			says: "ansible-core is not the collection's pinned (unread) ()"},
		// THE HOST ROLE'S SHARDS: its tasks, and the collection's tests, run them; a role
		// other than the host's, and the rest of the collection, do not.
		"the host role's tasks": {path: "ansible_collections/junioryono/billet/roles/host/tasks/main.yml",
			runs: hostRoleShards, says: "running CI's host-lifecycle retirement shards"},
		"a scenario": {path: "ansible_collections/junioryono/billet/tests/x-check.yml", runs: hostRoleShards},
		"another role's task": {path: "ansible_collections/junioryono/billet/roles/ssh_access/tasks/main.yml",
			runs: everyCheck, says: "neither the host role nor the collection's tests changed"},
		"no ansible.posix": {path: "ansible_collections/junioryono/billet/roles/host/tasks/main.yml",
			env: "PREMERGE_ANSIBLE_COLLECTIONS=/nonexistent", code: 1, runs: everyCheck,
			says:    "ansible.posix is not the collection's pinned 2.2.2 (none found)",
			failure: "ansible.posix at its pin"},
		"one shard failing": {path: "ansible_collections/junioryono/billet/roles/host/tasks/main.yml",
			env: "FAIL_SHARD=parity-network", code: 1, runs: hostRoleShards,
			failure: "the collection's retirement parity-network"},
		"no sudo": {path: "ansible_collections/junioryono/billet/roles/host/tasks/main.yml",
			env: "FAKE_SUDO_FAIL=1", code: 1, runs: everyCheck,
			says:    "sudo -n is refused here, which the host-lifecycle retirement shards need",
			failure: "sudo for the host-lifecycle shards"},
	} {
		root, remote, base := premergeFixture(t)

		// THE PIN ITSELF IS THE CHANGE where the case gives one, written as it says.
		if tc.pin != nil {
			hookWrite(t, root, tc.path, *tc.pin)
		} else {
			appendChange(t, root, tc.path)
		}

		var extra []string
		if tc.env != "" {
			extra = append(extra, tc.env)
		}

		code, out, steps := runPremerge(t, root, remote, []string{base}, extra...)
		if code != tc.code || (tc.says != "" && !strings.Contains(out, tc.says)) {
			t.Errorf("%s: exit %d, want %d saying %q\n%s", name, code, tc.code, tc.says, out)
		}

		if want := premergeSteps(base, tc.path, false, tc.runs); !slices.Equal(steps, want) {
			t.Errorf("%s: premerge.sh ran\n%q\nwant\n%q\n%s", name, steps, want, out)
		}

		failure := tc.failure
		if failure == "" {
			failure = "ansible-core at its pin"
		}

		if tc.code == 1 && !strings.Contains(out, "premerge:   "+failure) {
			t.Errorf("%s: the run's failures do not name %q:\n%s", name, failure, out)
		}
	}
}

// appendChange changes path in root by appending to it, never replacing it, so a
// stand-in there keeps running; a path not there is made.
func appendChange(t *testing.T, root, path string) {
	t.Helper()

	full := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}

	// UNDER ForkLock, as every executable a test writes: a stand-in here is one.
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	f, err := os.OpenFile(full, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o755)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.WriteString("\n# changed\n"); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// A HEAVY LOCK ANOTHER RUN HOLDS IS SAID, AND WAITED FOR ONCE: with the host role
// changed and the lock held past PREMERGE_HEAVY_WAIT, the first shard says the lock did
// not come, the other three are not run and say why, every one of the four fails the
// run, and the scenario stand-in is never asked for a shard.
func TestThePreMergeGateSaysAHeavyLockItCouldNotTake(t *testing.T) {
	t.Parallel()
	requireLockTool(t)

	if !lookPath("flock") {
		t.Skip("the heavy lock needs flock")
	}

	root, remote, base := premergeFixture(t)
	appendChange(t, root, "ansible_collections/junioryono/billet/roles/host/tasks/main.yml")

	lock := filepath.Join(t.TempDir(), "heavy.lock")
	ready := filepath.Join(t.TempDir(), "held")
	holder := exec.CommandContext(t.Context(), "flock", lock, "sh", "-c", "touch "+ready+"; sleep 60")
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = holder.Process.Kill()
		_ = holder.Wait()
	})

	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(ready); err == nil {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("the lock's holder never took it")
		}
	}

	code, out, steps := runPremerge(t, root, remote, []string{base}, "PREMERGE_HEAVY_LOCK="+lock, "PREMERGE_HEAVY_WAIT=1")
	if code != 1 || !strings.Contains(out, "was held by another run for all of PREMERGE_HEAVY_WAIT (1 s)") {
		t.Errorf("exit %d, want 1 saying the lock was held\n%s", code, out)
	}

	for _, shard := range []string{"parity-basic", "parity-negative", "parity-network", "resume"} {
		if !strings.Contains(out, "premerge:   the collection's retirement "+shard) {
			t.Errorf("the run's failures do not name the %s shard:\n%s", shard, out)
		}
	}

	if got := strings.Count(out, "is not run: the heavy lock did not come for an earlier shard"); got != 3 {
		t.Errorf("%d shards said they were not run for the lock, want the three after the first:\n%s", got, out)
	}

	for _, step := range steps {
		if strings.HasPrefix(step, "scenario shard=") {
			t.Errorf("the scenario was asked for a shard while the lock was held: %s", step)
		}
	}
}
