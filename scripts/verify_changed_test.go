package scripts_test

import (
	"bytes"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// verifyFixture is a throwaway module shaped like billet for scripts/verify-changed.sh:
// main and origin/main hold package a, whose test always fails, so any run that
// reaches a package nobody changed fails; e, whose test passes and reads a
// testdata file; f, which imports g; scripts, which the hook and skill files
// select; a docs page; and a scripts/gates/docs.sh that stands in for Sphinx. HEAD
// is a working branch. The returned bin directory holds stand-ins for
// golangci-lint, sphinx-build and terraform that record their argv and exit as
// told; tools/lint is a nested module whose cmd/billetlint is a stand-in that
// the script really builds, and that records its marker, its platform and each
// argument in bin/billetlint.argv and exits 3 when FAKE_BILLETLINT_STATUS is 1.
func verifyFixture(t *testing.T) (dir, bin string) {
	t.Helper()

	return verifyFixtureNamed(t, "repo")
}

// verifyFixtureNamed is verifyFixture in a checkout directory of the given name.
func verifyFixtureNamed(t *testing.T, name string) (dir, bin string) {
	t.Helper()

	dir = filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	hookGit(t, dir, "init", "-q", "-b", "main")
	hookGit(t, dir, "config", "user.email", "test@example.com")
	hookGit(t, dir, "config", "user.name", "test")
	hookGit(t, dir, "config", "commit.gpgsign", "false")

	for rel, body := range map[string]string{
		"go.mod":                            "module example.com/fixture\n\ngo 1.22\n",
		"a/a.go":                            "package a\n\nfunc A() int { return 1 }\n",
		"a/a_test.go":                       "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { t.Fatal(\"package a was tested\") }\n",
		"e/e.go":                            "package e\n\nfunc E() int { return 1 }\n",
		"e/e_test.go":                       "package e\n\nimport \"testing\"\n\nfunc TestE(t *testing.T) { t.Log(\"package e was tested\") }\n",
		"e/testdata/in.txt":                 "one\n",
		"g/g.go":                            "package g\n\nfunc G() int { return 7 }\n",
		"f/f.go":                            "package f\n\nimport \"example.com/fixture/g\"\n\nfunc F() int { return g.G() }\n",
		"scripts/s_test.go":                 "package scripts\n\nimport \"testing\"\n\nfunc TestS(t *testing.T) {}\n",
		"docs/index.rst":                    "Fixture\n=======\n",
		"scripts/verify-readers.tsv":        "# What reads a file by a path.\n",
		"tools/lint/go.mod":                 "module example.com/fixture/tools/lint\n\ngo 1.22\n",
		"tools/lint/cmd/billetlint/main.go": fakeBilletlint,
		"cmd/billet/main.go":                "package main\n\nfunc main() {}\n",
		"cmd/billet/clireference_test.go":   fakeCLIReference,
		"internal/ops/fam/fam.go":           "package fam\n\nfunc Fam() int { return 1 }\n",
		"internal/ops/fam/gone.go":          "package fam\n\nfunc Gone() int { return 1 }\n",
		"internal/cli/cli.go":               "package cli\n\nfunc Run() int { return 1 }\n",
	} {
		hookWrite(t, dir, rel, body)
	}

	// THE TREE'S INVENTORIES, each a package of its own whose named tests record that they ran.
	for _, inv := range fixtureInventories {
		pkg := filepath.Base(inv.dir)
		hookWrite(t, dir, inv.dir+"/inv.go", "package "+pkg+"\n\nfunc Inv() int { return 1 }\n")
		hookWrite(t, dir, inv.dir+"/inv_test.go", fakeInventory(pkg, inv.tests))
	}

	if err := os.MkdirAll(filepath.Join(dir, "scripts", "gates"), 0o755); err != nil {
		t.Fatal(err)
	}

	writeExecutable(t, filepath.Join(dir, "scripts", "gates", "docs.sh"), "#!/bin/sh\necho fixture docs built\nexit \"${FAKE_DOCS_STATUS:-0}\"\n")

	hookGit(t, dir, "add", ".")
	hookGit(t, dir, "commit", "-q", "-m", "base")
	hookGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	hookGit(t, dir, "checkout", "-q", "-b", "junior-oct15-work")

	bin = t.TempDir()
	for _, name := range []string{"sphinx-build", "terraform"} {
		writeExecutable(t, filepath.Join(bin, name), "#!/bin/sh\nprintf '%s\\n' \"$@\" >> \""+
			filepath.Join(bin, name+".argv")+"\"\nexit \"${VERIFY_FAKE_STATUS:-0}\"\n")
	}

	// golangci-lint records the platform it was asked to lint for before its
	// arguments, and fails for VERIFY_FAKE_STATUS=1 or when VERIFY_FAKE_LINT_FAILS
	// names that GOOS.
	writeExecutable(t, filepath.Join(bin, "golangci-lint"), "#!/bin/sh\n{ printf 'GOOS=%s GOARCH=%s\\n' \"${GOOS-}\" "+
		"\"${GOARCH-}\"; printf '%s\\n' \"$@\"; } >> \""+filepath.Join(bin, "golangci-lint.argv")+"\"\n"+
		"[ \"${VERIFY_FAKE_LINT_FAILS-}\" = \"${GOOS-}\" ] && [ -n \"${GOOS-}\" ] && exit 1\n"+
		"exit \"${VERIFY_FAKE_STATUS:-0}\"\n")

	return dir, bin
}

// otherPlatforms are the platforms verify-changed.sh vets and lints for besides
// this one: darwin/arm64 and linux/amd64, less this host's.
func otherPlatforms() []string {
	var out []string

	for _, p := range []string{"darwin/arm64", "linux/amd64"} {
		if p != runtime.GOOS+"/"+runtime.GOARCH {
			out = append(out, p)
		}
	}

	return out
}

// otherOS is the one of otherPlatforms whose GOOS is not this host's: a file named for
// its GOOS is compiled there and never here.
func otherOS() string {
	for _, p := range otherPlatforms() {
		if goos, _, _ := strings.Cut(p, "/"); goos != runtime.GOOS {
			return p
		}
	}

	panic("no other platform has a GOOS of its own")
}

// lintCalls is what the fixture's golangci-lint records for one run over pkgs: this
// platform's pass, its platform unset, then each other platform's.
func lintCalls(pkgs ...string) string {
	args := "run\n--allow-serial-runners\n--concurrency=4\n" + strings.Join(pkgs, "\n") + "\n"
	out := "GOOS= GOARCH=\n" + args

	for _, p := range otherPlatforms() {
		goos, goarch, _ := strings.Cut(p, "/")
		out += "GOOS=" + goos + " GOARCH=" + goarch + "\n" + args
	}

	return out
}

// fakeBilletlint is the fixture's cmd/billetlint: it appends its marker and
// "GOOS/GOARCH" to FAKE_BILLETLINT_LOG, then each argument quoted on its own line,
// so one argument holding a space cannot pass for two; and it reports a finding
// when FAKE_BILLETLINT_STATUS is 1.
const fakeBilletlint = `package main

import (
	"fmt"
	"os"
)

const marker = "v1"

func main() {
	log, err := os.OpenFile(os.Getenv("FAKE_BILLETLINT_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	fmt.Fprintf(log, "%s %s/%s\n", marker, os.Getenv("GOOS"), os.Getenv("GOARCH"))
	for _, arg := range os.Args[1:] {
		fmt.Fprintf(log, "  %q\n", arg)
	}
	log.Close()
	if os.Getenv("FAKE_BILLETLINT_STATUS") == "1" {
		fmt.Fprintln(os.Stderr, "fixture: a bare executable write")
		os.Exit(3)
	}
}
`

// fixtureInventories is three of verify-changed.sh's inventories, each package and the tests it
// runs there by name, in the script's order; the fixture holds no other inventory's package, which
// verify then says it does not run.
var fixtureInventories = []struct {
	dir   string
	tests []string
}{
	{"internal/app", []string{"TestNoPostgresOpenOutsideTheAssemblyEscapesTheBudget",
		"TestOnlyTheEvictionPassSweepsTheKernelMappings", "TestATargetsCredentialIsChosenInOnePlace"}},
	{"internal/ops/host", []string{"TestNoRunningNodeReadsTheBackupBlock"}},
	{"internal/state", []string{"TestTheAllowlistTableNamesEveryRawStatement", "TestOnlyTheTestLedgerMigratesShortOfTheSchema",
		"TestOnlyTheTestLedgerStretchesTheStartupBudget", "TestEveryControlPlaneIdentityReadHonoursTheConfiguredOne"}},
}

// fakeInventory is an inventory package's tests in the fixture: each named one records its
// package and name in FAKE_INVENTORY_LOG, and fails where FAKE_INVENTORY_FAIL names its package;
// any other fails, so a run that tested the package whole shows.
func fakeInventory(pkg string, tests []string) string {
	var b strings.Builder

	b.WriteString("package " + pkg + "\n\nimport (\n\t\"os\"\n\t\"os/exec\"\n\t\"testing\"\n)\n\n")
	b.WriteString("func record(t *testing.T) {\n\tif err := exec.Command(\"sh\", \"-c\", " +
		"\"printf '%s\\\\n' \\\"$1\\\" >>\\\"$FAKE_INVENTORY_LOG\\\"\", \"sh\", \"" + pkg +
		" \"+t.Name()).Run(); err != nil {\n\t\tt.Fatal(err)\n\t}\n\tif os.Getenv(\"FAKE_INVENTORY_FAIL\") == \"" + pkg +
		"\" {\n\t\tt.Fatal(\"fixture: an inventory that finds something unregistered\")\n\t}\n}\n\n")

	for _, name := range tests {
		b.WriteString("func " + name + "(t *testing.T) { record(t) }\n\n")
	}

	b.WriteString("func TestTheWholePackage(t *testing.T) { t.Fatal(\"" + pkg + " was tested whole\") }\n")

	return b.String()
}

// fakeCLIReference is the fixture's cmd/billet tests: the two the CLI reference is
// held by record their names in FAKE_CLI_LOG, and the first fails when
// FAKE_CLI_REFERENCE is fail; any other test of the package fails, so a run that
// tested cmd/billet whole rather than by name fails. The record is written by a
// shell, whose writes Go's test cache never sees, so a result it may cache is
// cached, and only -count=1 makes a second run test again.
const fakeCLIReference = `package main

import (
	"os"
	"os/exec"
	"testing"
)

func record(t *testing.T) {
	if err := exec.Command("sh", "-c", "printf '%s\\n' \"$1\" >>\"$FAKE_CLI_LOG\"", "sh", t.Name()).Run(); err != nil {
		t.Fatal(err)
	}
}

func TestTheCLIReferenceMatchesTheCommands(t *testing.T) {
	record(t)
	if os.Getenv("FAKE_CLI_REFERENCE") == "fail" {
		t.Fatal("fixture: a flag the reference does not document")
	}
}

func TestEveryDocumentedCommandDispatchesToItsFlagSet(t *testing.T) { record(t) }

func TestSomethingElse(t *testing.T) { t.Fatal("cmd/billet was tested whole") }
`

// runVerify runs the script in dir with the stand-ins first on PATH, and answers
// its exit status and combined output.
func runVerify(t *testing.T, dir, bin string, extraEnv ...string) (int, string) {
	t.Helper()

	cmd := verifyCommand(t, dir, bin, extraEnv...)

	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	err := cmd.Run()
	if err == nil {
		return 0, out.String()
	}

	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode(), out.String()
	}

	t.Fatalf("run %s: %v\n%s", cmd.Path, err, out.String())

	return -1, ""
}

// verifyCommand is the script in dir, with the stand-ins first on PATH and nothing
// of this run's VERIFY_, GOFLAGS, GOOS or GOARCH, ready to start.
func verifyCommand(t *testing.T, dir, bin string, extraEnv ...string) *exec.Cmd {
	t.Helper()

	script, err := filepath.Abs("verify-changed.sh")
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), script)
	cmd.Dir = dir

	var env []string

	for _, kv := range hookEnv() {
		if !strings.HasPrefix(kv, "PATH=") && !strings.HasPrefix(kv, "VERIFY_") && !strings.HasPrefix(kv, "GOFLAGS=") &&
			!strings.HasPrefix(kv, "GOOS=") && !strings.HasPrefix(kv, "GOARCH=") {
			env = append(env, kv)
		}
	}

	env = append(env, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_BILLETLINT_LOG="+filepath.Join(bin, "billetlint.argv"), "FAKE_CLI_LOG="+filepath.Join(bin, "cli.argv"),
		"FAKE_INVENTORY_LOG="+filepath.Join(bin, "inventory.argv"))
	env = append(env, extraEnv...)
	cmd.Env = env

	return cmd
}

// recorded is what a stand-in was called with, one argument per line; empty when
// it was never called.
func recorded(t *testing.T, bin, name string) string {
	t.Helper()

	body, err := os.ReadFile(filepath.Join(bin, name+".argv"))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}

	if err != nil {
		t.Fatal(err)
	}

	return string(body)
}

// forksafeCalls is what the fixture's billetlint records for one run of
// verify-changed.sh over pkgs: darwin/arm64, then linux/amd64, each with the
// marker its source was built with and every argument on its own line.
func forksafeCalls(marker string, pkgs ...string) string {
	var b strings.Builder

	for _, platform := range []string{"darwin/arm64", "linux/amd64"} {
		b.WriteString(marker + " " + platform + "\n")

		for _, arg := range append([]string{"-forksafe"}, pkgs...) {
			b.WriteString("  \"" + arg + "\"\n")
		}
	}

	return b.String()
}

func wantVerify(t *testing.T, out string, code, wantCode int, says ...string) {
	t.Helper()

	if code != wantCode {
		t.Errorf("exit %d, want %d\n%s", code, wantCode, out)
	}

	for _, s := range says {
		if !strings.Contains(out, s) {
			t.Errorf("the output does not say %q\n%s", s, out)
		}
	}
}

// EVERY TEST A GATE RUNS BY NAME IS DECLARED IN THE PACKAGE IT RUNS: `go test -run`
// with a pattern that matches nothing says ok, so a renamed test would leave its step
// green and checking nothing.
func TestEveryTestAGateRunsByNameIsDeclared(t *testing.T) {
	t.Parallel()

	byName := regexp.MustCompile(`-run '\^\(([A-Za-z0-9_|]+)\)\$' (\./[A-Za-z0-9_/.-]+)`)
	names := 0

	for _, script := range []string{"verify-changed.sh", "gates/premerge.sh"} {
		body := strings.ReplaceAll(readFile(t, script), "\\\n", " ")
		matches := byName.FindAllStringSubmatch(body, -1)

		// EVERY -run IS ONE THIS READS: another shape would be passed over unread.
		if runs := strings.Count(body, "-run "); runs != len(matches) {
			t.Errorf("%s gives -run %d times and %d are `-run '^(A|B)$' ./pkg`; write each in that shape", script,
				runs, len(matches))
		}

		for _, m := range matches {
			declared := testsDeclaredIn(t, filepath.Join("..", filepath.FromSlash(m[2])))

			for _, name := range strings.Split(m[1], "|") {
				names++

				if !declared[name] {
					t.Errorf("%s runs %s in %s by name, and no test of that name is declared there", script, name, m[2])
				}
			}
		}
	}

	// THE READ FINDS WHAT IT IS FOR: the tree's indexes, this test among them, and the
	// CLI reference.
	if names < 15 {
		t.Fatalf("read %d tests run by name, fewer than the seven verify-changed.sh runs and the eight premerge.sh does", names)
	}
}

// testsDeclaredIn is every top-level function a test file in dir declares, as the
// parser reads it: never a name in a string or a comment.
func testsDeclaredIn(t *testing.T, dir string) map[string]bool {
	t.Helper()

	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("%s holds no test file (%v)", dir, err)
	}

	declared := map[string]bool{}
	fset := token.NewFileSet()

	for _, f := range files {
		file, err := parser.ParseFile(fset, f, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}

		for _, d := range file.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil {
				declared[fn.Name.Name] = true
			}
		}
	}

	return declared
}

// MAKE VERIFY CHECKS WHAT CHANGED, AND ONLY THAT. Package a's test fails in every
// fixture, so a run that tested an unchanged package would fail; each case below
// that passes proves the run stayed inside the change, and each that fails
// proves the gate can.
func TestVerifyChecksTheChangedPackagesAndNothingElse(t *testing.T) {
	t.Parallel()

	t.Run("nothing changed", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "nothing changed against origin/main")

		if got := recorded(t, bin, "golangci-lint"); got != "" {
			t.Errorf("golangci-lint ran with nothing changed: %q", got)
		}

		if got := recorded(t, bin, "billetlint"); got != "" || strings.Contains(out, "building billetlint") {
			t.Errorf("billetlint was built or ran with nothing changed: %q\n%s", got, out)
		}
	})

	t.Run("a committed package is built, vetted, tested and linted", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "b/b.go", "package b\n\nfunc B() int { return 2 }\n")
		hookWrite(t, dir, "b/b_test.go", "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {}\n")
		hookGit(t, dir, "add", ".")
		hookGit(t, dir, "commit", "-q", "-m", "b")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "go build ./...", "$ go vet ./b", "$ go test -p 2 ./b", "ok  \texample.com/fixture/b",
			"every check that ran passed")

		if strings.Contains(out, "./a") {
			t.Errorf("the unchanged package a was named:\n%s", out)
		}

		if got, want := recorded(t, bin, "golangci-lint"), lintCalls("./b"); got != want {
			t.Errorf("golangci-lint was called with %q, want %q", got, want)
		}

		// BOTH PLATFORMS CI LINTS, from the binary the script built out of
		// tools/lint, on the changed package alone.
		if got, want := recorded(t, bin, "billetlint"), forksafeCalls("v1", "./b"); got != want {
			t.Errorf("billetlint was called with %q, want %q\n%s", got, want, out)
		}
	})

	// A CHANGE TO ANY PACKAGE RUNS THE TREE'S INDEXES, which read the whole tree: a
	// stale ci-scope replay rule or fuzz matrix fails the run although scripts/ itself
	// is unchanged, which is how #1034 and #1087 broke main.
	t.Run("a package change runs the tree's indexes, and a stale one fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "scripts/index_test.go", "package scripts\n\nimport \"testing\"\n\n"+
			"func TestEveryFuzzTargetIsSearchedNightly(t *testing.T) { t.Fatal(\"fixture: a fuzz target is missing\") }\n")
		hookGit(t, dir, "add", ".")
		hookGit(t, dir, "commit", "-q", "-m", "a stale index on the base")
		hookGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
		hookWrite(t, dir, "b/b.go", "package b\n\nfunc B() int { return 2 }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "TestEveryFuzzTargetIsSearchedNightly", "fixture: a fuzz target is missing",
			"FAILED: the tree's indexes")
	})

	// AND THE READER MAP, which a test reading a path outside its package makes wrong
	// without touching scripts/ (#1567 did, and main failed until #1585), and which a
	// removal alone can make wrong: a reader it names left holding no Go file.
	t.Run("a removal runs the reader map's tests, and a stale map fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "scripts/readers_test.go", "package scripts\n\nimport \"testing\"\n\n"+
			"func TestTheRepositorysReadersAreSelected(t *testing.T) { t.Fatal(\"fixture: a read no line selects\") }\n\n"+
			"func TestEveryDeclaredReaderExists(t *testing.T) { t.Fatal(\"fixture: a declared reader is gone\") }\n")
		hookGit(t, dir, "add", ".")
		hookGit(t, dir, "commit", "-q", "-m", "a stale reader map on the base")
		hookGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
		hookGit(t, dir, "rm", "-q", "e/e_test.go")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "fixture: a read no line selects", "fixture: a declared reader is gone",
			"FAILED: the tree's indexes")
	})

	// A REMOVAL THAT IS NOT GO is due too: a line of the map may name the path gone.
	t.Run("a removal of a path that is not Go runs the indexes", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "scripts/readers_test.go", "package scripts\n\nimport \"testing\"\n\n"+
			"func TestEveryDeclaredReaderExists(t *testing.T) { t.Fatal(\"fixture: a declared path is gone\") }\n")
		hookGit(t, dir, "add", ".")
		hookGit(t, dir, "commit", "-q", "-m", "a stale reader map on the base")
		hookGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
		hookGit(t, dir, "rm", "-q", "docs/index.rst")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "fixture: a declared path is gone", "FAILED: the tree's indexes")
	})

	// THE INDEXES RUN UNCACHED BESIDE scripts' OWN TESTS: scripts selected by a change to
	// what its tests read is tested through the cache, which cannot see what git lists.
	t.Run("the indexes run by name when scripts is tested too", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "scripts/index_test.go", "package scripts\n\nimport \"testing\"\n\n"+
			"func TestEveryFuzzTargetIsSearchedNightly(t *testing.T) { t.Fatal(\"fixture: a fuzz target is missing\") }\n")
		hookGit(t, dir, "add", ".")
		hookGit(t, dir, "commit", "-q", "-m", "a stale index on the base")
		hookGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
		hookWrite(t, dir, ".claude/hooks/guard.py", "print('hook')\n")
		hookWrite(t, dir, "b/b.go", "package b\n\nfunc B() int { return 2 }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "$ go test -count=1 -run ^(TestCIScopeReplayRuleCoversTheReplayClosure|",
			"FAILED: the tree's indexes")
	})

	t.Run("a forksafe finding fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "e/e.go", "package e\n\nfunc E() int { return 2 }\n")

		code, out := runVerify(t, dir, bin, "FAKE_BILLETLINT_STATUS=1")
		wantVerify(t, out, code, 1, "fixture: a bare executable write",
			"FAILED: billetlint forksafe darwin/arm64 billetlint forksafe linux/amd64")
	})

	t.Run("billetlint is this checkout's, uncommitted edits included", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "b/b.go", "package b\n\nfunc B() int { return 2 }\n")
		hookWrite(t, dir, "e/e.go", "package e\n\nfunc E() int { return 2 }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "building billetlint from tools/lint")

		if got, want := recorded(t, bin, "billetlint"), forksafeCalls("v1", "./b", "./e"); got != want {
			t.Errorf("billetlint was called with %q, want %q\n%s", got, want, out)
		}

		// AN EDIT TO A SOURCE ALREADY BUILT, its name unchanged, is the binary the
		// next run lints with, on both platforms.
		main := filepath.Join(dir, "tools", "lint", "cmd", "billetlint", "main.go")
		hookWrite(t, dir, "tools/lint/cmd/billetlint/main.go",
			strings.Replace(string(mustRead(t, main)), `marker = "v1"`, `marker = "v2"`, 1))

		if err := os.Remove(filepath.Join(bin, "billetlint.argv")); err != nil {
			t.Fatal(err)
		}

		code, out = runVerify(t, dir, bin)
		wantVerify(t, out, code, 0)

		if got, want := recorded(t, bin, "billetlint"), forksafeCalls("v2", "./b", "./e"); got != want {
			t.Errorf("after the edit billetlint was called with %q, want %q\n%s", got, want, out)
		}
	})

	t.Run("billetlint that does not build fails the run, and the rest still runs", func(t *testing.T) {
		t.Parallel()

		// THE BROKEN ANALYZER IS IN THE BASE, so tools/lint is no changed module
		// and its own build, vet and test never run: billetlint's build is the one
		// step here that can fail.
		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "tools/lint/cmd/billetlint/broken.go", "package main\n\nfunc broken() { undefined() }\n")
		hookGit(t, dir, "add", ".")
		hookGit(t, dir, "commit", "-q", "-m", "a broken analyzer")
		hookGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
		hookWrite(t, dir, "e/e.go", "package e\n\nfunc E() int { return 2 }\n")
		hookWrite(t, dir, "docs/index.rst", "Fixture\n=======\n\nMore.\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "FAILED: billetlint (could not build tools/lint)", "fixture docs built")

		if got := recorded(t, bin, "billetlint"); got != "" {
			t.Errorf("a billetlint that did not build ran: %q", got)
		}
	})

	// THE TREE'S INVENTORIES RUN FOR ANY GO CHANGE, by name in their own packages, which
	// nothing else selects (#2355): a change to a package no inventory is in runs each.
	t.Run("any Go change runs every inventory of the tree by name", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "e/e.go", "package e\n\nfunc E() int { return 2 }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "TestNoRunningNodeReadsTheBackupBlock)$ ./internal/ops/host",
			"internal/store/ceph holds no Go file here, so its inventory is not run", "every check that ran passed")

		var want strings.Builder
		for _, inv := range fixtureInventories {
			for _, name := range inv.tests {
				want.WriteString(filepath.Base(inv.dir) + " " + name + "\n")
			}
		}

		if got := recorded(t, bin, "inventory"); got != want.String() {
			t.Errorf("the inventories ran as %q, want %q\n%s", got, want.String(), out)
		}

		// UNCACHED: a second run with nothing changed since runs them again, since a walk of the
		// tree is a read the test cache does not record whole.
		code, out = runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "every check that ran passed")

		if got := recorded(t, bin, "inventory"); got != want.String()+want.String() {
			t.Errorf("a second run's inventories ran as %q, want each again\n%s", got, out)
		}
	})

	// AN INVENTORY'S OWN PACKAGE TESTED WHOLE still runs it by name, uncached, since a whole suite
	// may answer from the test cache; every other inventory runs too, and a change that is no Go
	// file and removes nothing runs none.
	t.Run("an inventory's package tested whole still runs it by name, and no Go change runs none", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "internal/state/inv.go", "package state\n\nfunc Inv() int { return 2 }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "state was tested whole", "FAILED: the root module: go test",
			"TestTheAllowlistTableNamesEveryRawStatement|TestOnlyTheTestLedgerMigratesShortOfTheSchema|"+
				"TestOnlyTheTestLedgerStretchesTheStartupBudget|TestEveryControlPlaneIdentityReadHonoursTheConfiguredOne)$ ./internal/state")

		got := recorded(t, bin, "inventory")

		for _, inv := range fixtureInventories {
			for _, name := range inv.tests {
				line := filepath.Base(inv.dir) + " " + name + "\n"

				// internal/state's named tests ran in its whole suite and by name besides.
				want := 1
				if inv.dir == "internal/state" {
					want = 2
				}

				if n := strings.Count(got, line); n != want {
					t.Errorf("%s ran %d times, want %d: %q", strings.TrimSpace(line), n, want, got)
				}
			}
		}

		dir, bin = verifyFixture(t)
		hookWrite(t, dir, "docs/index.rst", "Fixture\n=======\n\nMore.\n")

		code, out = runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "every check that ran passed")

		if got := recorded(t, bin, "inventory"); got != "" {
			t.Errorf("a change to no Go file ran the inventories: %q", got)
		}
	})

	// AN INVENTORY THAT FAILS FAILS THE RUN, by its own name.
	t.Run("an inventory that fails fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "e/e.go", "package e\n\nfunc E() int { return 2 }\n")

		code, out := runVerify(t, dir, bin, "FAKE_INVENTORY_FAIL=host")
		wantVerify(t, out, code, 1, "an inventory that finds something unregistered", "FAILED: the tree's inventories")
	})

	// A COMMAND'S FLAGS CHANGE IN ITS FAMILY OR THE COMMAND LINE, and the tests that hold
	// them to docs/reference/cli.md are cmd/billet's (#1479): run by name, the rest of
	// cmd/billet untested, for a change there that is not a test, a removal included.
	t.Run("a command family's change runs the CLI reference by name", func(t *testing.T) {
		t.Parallel()

		for name, change := range map[string]func(t *testing.T, dir string){
			"an edit": func(t *testing.T, dir string) {
				t.Helper()
				hookWrite(t, dir, "internal/ops/fam/fam.go", "package fam\n\nfunc Fam() int { return 2 }\n")
			},
			"a removal": func(t *testing.T, dir string) {
				t.Helper()
				hookGit(t, dir, "rm", "-q", "internal/ops/fam/gone.go")
			},
			"a family removed": func(t *testing.T, dir string) {
				t.Helper()
				hookGit(t, dir, "rm", "-q", "-r", "internal/ops/fam")
			},
			"the command line": func(t *testing.T, dir string) {
				t.Helper()
				hookWrite(t, dir, "internal/cli/cli.go", "package cli\n\nfunc Run() int { return 2 }\n")
			},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				dir, bin := verifyFixture(t)
				change(t, dir)

				code, out := runVerify(t, dir, bin)
				wantVerify(t, out, code, 0, "the CLI reference: ", "./cmd/billet", "every check that ran passed")

				want := "TestTheCLIReferenceMatchesTheCommands\nTestEveryDocumentedCommandDispatchesToItsFlagSet\n"
				if got := recorded(t, bin, "cli"); got != want {
					t.Errorf("cmd/billet's tests ran as %q, want %q\n%s", got, want, out)
				}
			})
		}
	})

	// A cmd/billet TESTED WHOLE needs no run by name: its own change selects it, and the
	// fixture's other test, which fails, shows it ran whole.
	t.Run("a command family's change beside cmd/billet's own tests cmd/billet whole", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "internal/ops/fam/fam.go", "package fam\n\nfunc Fam() int { return 2 }\n")
		hookWrite(t, dir, "cmd/billet/main.go", "package main\n\nfunc main() { _ = 1 }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "cmd/billet was tested whole", "FAILED: the root module: go test")

		if strings.Contains(out, "the CLI reference: ") {
			t.Errorf("the CLI reference ran by name beside cmd/billet's whole suite:\n%s", out)
		}
	})

	t.Run("a command family's test, or another package, runs no CLI reference", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "internal/ops/fam/fam_test.go", "package fam\n\nimport \"testing\"\n\nfunc TestFam(t *testing.T) {}\n")
		hookWrite(t, dir, "internal/ops/fam/testdata/x.go", "package x\n")
		hookWrite(t, dir, "e/e.go", "package e\n\nfunc E() int { return 2 }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "./internal/ops/fam", "every check that ran passed")

		if got := recorded(t, bin, "cli"); got != "" || strings.Contains(out, "the CLI reference") {
			t.Errorf("the CLI reference ran for a test file and another package: %q\n%s", got, out)
		}
	})

	t.Run("a CLI reference that fails fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "internal/ops/fam/fam.go", "package fam\n\nfunc Fam() int { return 2 }\n")

		code, out := runVerify(t, dir, bin, "FAKE_CLI_REFERENCE=fail")
		wantVerify(t, out, code, 1, "fixture: a flag the reference does not document", "FAILED: the CLI reference",
			"$ go test -p 2 ./internal/ops/fam")
	})

	// THE RUN BY NAME IS NEVER ANSWERED FROM THE TEST CACHE: a second run tests again.
	t.Run("a second run tests the CLI reference again", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "internal/ops/fam/fam.go", "package fam\n\nfunc Fam() int { return 2 }\n")

		for range 2 {
			if err := os.Remove(filepath.Join(bin, "cli.argv")); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}

			code, out := runVerify(t, dir, bin)
			wantVerify(t, out, code, 0, "the CLI reference: ")

			if got := recorded(t, bin, "cli"); !strings.Contains(got, "TestTheCLIReferenceMatchesTheCommands") {
				t.Errorf("cmd/billet's tests were not run again, as %q:\n%s", got, out)
			}
		}
	})

	t.Run("a checkout without cmd/billet fails the CLI reference", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookGit(t, dir, "rm", "-q", "-r", "cmd/billet")
		hookWrite(t, dir, "internal/ops/fam/fam.go", "package fam\n\nfunc Fam() int { return 2 }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "FAILED: the CLI reference (no cmd/billet)")
	})

	// THE OTHER PLATFORM CI CHECKS IS VETTED AND LINTED TOO, on the changed packages
	// alone (#1456): a Mac never compiles a _linux.go file, which CI's lint job does.
	// Each platform's pass takes the packages with files for it, so a package whose
	// only file is the other platform's is checked there and named here.
	t.Run("a package with files only for the other platform is checked there", func(t *testing.T) {
		t.Parallel()

		other := otherOS()
		goos, goarch, _ := strings.Cut(other, "/")

		// BESIDE A PACKAGE THAT BUILDS EVERYWHERE, so each pass's own list is told from
		// the selection whole.
		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "e/e.go", "package e\n\nfunc E() int { return 2 }\n")
		hookWrite(t, dir, "l/l_"+goos+"_test.go", "package l\n\nimport \"testing\"\n\nfunc TestL(t *testing.T) {}\n")
		hookWrite(t, dir, "l/l_"+goos+".go", "package l\n\nfunc L() int { return 1 }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "./l has no Go file for "+runtime.GOOS+"/"+runtime.GOARCH,
			"$ go vet ./e\n", "$ go test -p 2 ./e\n", "$ env GOOS="+goos+" GOARCH="+goarch+" go vet ./e ./l\n")

		// pkgsFor is what a pass for platform p takes: ./e everywhere, ./l where its
		// files build.
		pkgsFor := func(p string) string {
			if pGOOS, _, _ := strings.Cut(p, "/"); pGOOS == goos {
				return "./e\n./l\n"
			}

			return "./e\n"
		}

		lint := "GOOS= GOARCH=\nrun\n--allow-serial-runners\n--concurrency=4\n./e\n"
		for _, p := range otherPlatforms() {
			pGOOS, pGOARCH, _ := strings.Cut(p, "/")
			lint += "GOOS=" + pGOOS + " GOARCH=" + pGOARCH + "\nrun\n--allow-serial-runners\n--concurrency=4\n" + pkgsFor(p)
		}

		var forksafe string
		for _, p := range []string{"darwin/arm64", "linux/amd64"} {
			forksafe += "v1 " + p + "\n  \"-forksafe\"\n" +
				strings.ReplaceAll(strings.ReplaceAll(pkgsFor(p), "./", "  \"./"), "\n", "\"\n")
		}

		if got := recorded(t, bin, "golangci-lint"); got != lint {
			t.Errorf("golangci-lint was called with %q, want %q\n%s", got, lint, out)
		}

		if got := recorded(t, bin, "billetlint"); got != forksafe {
			t.Errorf("billetlint was called with %q, want %q\n%s", got, forksafe, out)
		}
	})

	t.Run("a vet finding only the other platform compiles fails the run", func(t *testing.T) {
		t.Parallel()

		other := otherOS()
		goos, _, _ := strings.Cut(other, "/")

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "v/v.go", "package v\n\nfunc V() int { return 1 }\n")
		hookWrite(t, dir, "v/v_"+goos+".go", "package v\n\nimport \"fmt\"\n\nfunc W() { fmt.Printf(\"%d\\n\", \"s\") }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "FAILED: the root module: go vet "+other)

		// THIS PLATFORM'S VET PASSED: the FAILED line names no other vet.
		at := strings.LastIndex(out, "FAILED: ")
		if at < 0 {
			t.Fatalf("the run named no failure:\n%s", out)
		}

		if strings.Contains(strings.ReplaceAll(out[at:], "the root module: go vet "+other, ""), "go vet") {
			t.Errorf("this platform's vet failed, where the file is not compiled:\n%s", out)
		}
	})

	// A PACKAGE THE HOST'S FILTER DROPPED is still checked for the platform it builds on:
	// a non-Go change runs the embed listing, which says the package does not build here.
	t.Run("a package that does not build here, selected by its embed, is checked where it builds", func(t *testing.T) {
		t.Parallel()

		other := otherOS()
		goos, goarch, _ := strings.Cut(other, "/")

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "l/x.txt", "one\n")
		hookWrite(t, dir, "l/l_"+goos+".go", "package l\n\nimport _ \"embed\"\n\n//go:embed x.txt\nvar X string\n")
		hookGit(t, dir, "add", ".")
		hookGit(t, dir, "commit", "-q", "-m", "a package for the other platform alone")
		hookGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
		hookWrite(t, dir, "l/x.txt", "two\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "l does not build on this host", "the root module: ./l (l/x.txt changed",
			"$ env GOOS="+goos+" GOARCH="+goarch+" go vet ./l\n")

		// NOTHING FOR THIS HOST, and each other platform's pass on ./l alone.
		if strings.Contains(out, "$ go vet ./l") || strings.Contains(out, "$ go test -p 2 ./l") {
			t.Errorf("./l was vetted or tested for this host, where it has no file:\n%s", out)
		}

		var lint, forksafe string

		for _, p := range otherPlatforms() {
			if pGOOS, pGOARCH, _ := strings.Cut(p, "/"); pGOOS == goos {
				lint += "GOOS=" + pGOOS + " GOARCH=" + pGOARCH + "\nrun\n--allow-serial-runners\n--concurrency=4\n./l\n"
			}
		}

		for _, p := range []string{"darwin/arm64", "linux/amd64"} {
			if pGOOS, _, _ := strings.Cut(p, "/"); pGOOS == goos {
				forksafe += "v1 " + p + "\n  \"-forksafe\"\n  \"./l\"\n"
			}
		}

		if got := recorded(t, bin, "golangci-lint"); got != lint {
			t.Errorf("golangci-lint was called with %q, want %q\n%s", got, lint, out)
		}

		if got := recorded(t, bin, "billetlint"); got != forksafe {
			t.Errorf("billetlint was called with %q, want %q\n%s", got, forksafe, out)
		}
	})

	// A PACKAGE go list DOES NOT NAME BACK is checked anyway, and the run fails: a go that
	// leaves e's record out of every per-platform listing.
	t.Run("a package the listing does not name is checked and fails the run", func(t *testing.T) {
		t.Parallel()

		realGo, err := exec.LookPath("go")
		if err != nil {
			t.Fatal(err)
		}

		dir, bin := verifyFixture(t)
		writeExecutable(t, filepath.Join(bin, "go"), "#!/bin/sh\nif [ \"$1\" = list ] && [ \"$2\" = -e ]; then\n\t"+
			realGo+" \"$@\" | awk -F '\\t' '$1 != \"example.com/fixture/e\"'\n\texit\nfi\nexec "+realGo+" \"$@\"\n")
		hookWrite(t, dir, "e/e.go", "package e\n\nfunc E() int { return 2 }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "go list named no package ./e", "FAILED: the root module: which packages build for",
			"$ go vet ./e\n")
	})

	// A READER THE MAP WRITES WITH ./ OR A TRAILING / is the package the go tool names.
	t.Run("a reader written with ./ or a trailing / selects its package", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "scripts/verify-readers.tsv", "# What reads a file by a path.\ndocs/index.rst\t./e/\n")
		hookGit(t, dir, "add", ".")
		hookGit(t, dir, "commit", "-q", "-m", "a reader written with ./ and a slash")
		hookGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
		hookWrite(t, dir, "docs/index.rst", "Fixture\n=======\n\nMore.\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "the root module: ./e (docs/index.rst is read by a path", "$ go vet ./e\n")
	})

	// A PACKAGE WITH FILES FOR NO PLATFORM HERE is checked nowhere, which fails the run.
	t.Run("a package that builds for no platform listed fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "n/n.go", "//go:build billetnever\n\npackage n\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "./n has no Go file for any of", "FAILED: the root module: ./n builds for none of")
	})

	// A NESTED MODULE IS VETTED FOR THE OTHER PLATFORM TOO, though only the root module
	// is linted: tools/lint's own change, beside a root package's.
	t.Run("a nested module's vet finding for the other platform fails the run", func(t *testing.T) {
		t.Parallel()

		other := otherOS()
		goos, _, _ := strings.Cut(other, "/")

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "tools/lint/cmd/billetlint/vet_"+goos+".go",
			"package main\n\nimport \"fmt\"\n\nfunc vetMe() { fmt.Printf(\"%d\\n\", \"s\") }\n")
		hookWrite(t, dir, "z/z.go", "package z\n\nfunc Z() int { return 1 }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "FAILED: ", "tools/lint: go vet "+other)
	})

	t.Run("a lint finding only for the other platform fails the run", func(t *testing.T) {
		t.Parallel()

		other := otherOS()
		goos, _, _ := strings.Cut(other, "/")

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "e/e.go", "package e\n\nfunc E() int { return 2 }\n")

		code, out := runVerify(t, dir, bin, "VERIFY_FAKE_LINT_FAILS="+goos)
		wantVerify(t, out, code, 1, "FAILED: golangci-lint "+other)
	})

	t.Run("an unformatted file fails gofmt", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "c/c.go", "package c\n\nfunc  C( ) int {return 3}\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "need gofmt -s", "c/c.go", "FAILED: gofmt")
	})

	t.Run("an untracked package's failing test fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "d/d.go", "package d\n")
		hookWrite(t, dir, "d/d_test.go",
			"package d\n\nimport \"testing\"\n\nfunc TestD(t *testing.T) { t.Fatal(\"package d was tested\") }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "package d was tested", "FAILED: the root module: go test")

		if strings.Contains(out, "package a was tested") {
			t.Errorf("the unchanged package a was tested:\n%s", out)
		}
	})

	t.Run("a staged edit to a test file selects its package", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n")
		hookGit(t, dir, "add", "a/a_test.go")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "$ go test -p 2 ./a", "./a (a/a_test.go changed)")
	})

	t.Run("a lint finding fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "e/e.go", "package e\n\nfunc E() int { return 2 }\n")

		code, out := runVerify(t, dir, bin, "VERIFY_FAKE_STATUS=1")
		wantVerify(t, out, code, 1, "FAILED: golangci-lint")
	})

	t.Run("a non-Go input selects the package that reads it", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "e/testdata/in.txt", "two\n")
		hookWrite(t, dir, ".claude/hooks/guard.py", "print('hook')\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "./e (e/testdata/in.txt changed beside it)",
			"./scripts (.claude/hooks/guard.py changed, and scripts/ tests what it says)", "$ go test -p 2 ./scripts ./e")
	})

	t.Run("a directory's CLAUDE.md selects nothing", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "e/CLAUDE.md", "Gates: scripts/gates/verify.sh.\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "changed paths: 1", "every check that ran passed")

		if strings.Contains(out, "go build") || strings.Contains(out, "./e") {
			t.Errorf("an instructions file selected a package:\n%s", out)
		}
	})

	t.Run("a Go file under testdata selects the package above it", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "e/testdata/src/fixture.go", "package fixture\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "./e (e/testdata/src/fixture.go changed)", "$ go test -p 2 ./e\n")
	})

	t.Run("docs and terraform name what CI runs and run what is cheap", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "docs/index.rst", "Fixture\n=======\n\nMore.\n")
		hookWrite(t, dir, "infra/main.tf", "locals {}\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "CI's docs job", "fixture docs built", "terraform.sh fmt, validate",
			"terraform.sh lint and scan")

		if got, want := recorded(t, bin, "terraform"), "fmt\n-check\ninfra/main.tf\n"; got != want {
			t.Errorf("terraform was called with %q, want %q", got, want)
		}

		if strings.Contains(out, "go build") {
			t.Errorf("a change with no Go in it built the module:\n%s", out)
		}
	})

	// THE APP'S GATE, for a change to what the app is built from (#1649): run with the pinned Node,
	// its failure the verify's, and without that Node said NOT checked, or a failure where
	// VERIFY_REQUIRE_APP asks for it, as premerge.sh does.
	appFixture := func(t *testing.T, node string) (string, string) {
		t.Helper()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, ".github/tool-versions.env", "NODE_VERSION=v99.0.0\n")
		writeExecutable(t, filepath.Join(dir, "scripts", "gates", "app.sh"),
			"#!/bin/sh\necho \"fixture app checked $1\"\nexit \"${FAKE_APP_STATUS:-0}\"\n")
		hookGit(t, dir, "add", ".")
		hookGit(t, dir, "commit", "-q", "-m", "the app's gate")
		hookGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")

		if node != "" {
			writeExecutable(t, filepath.Join(bin, "node"), "#!/bin/sh\necho "+node+"\n")
		}

		return dir, bin
	}

	for _, input := range []string{"internal/api/openapi.json", "app/src/api/schema.ts", ".github/tool-versions.env",
		"scripts/gates/app.sh"} {
		t.Run(input+" runs the app's gate with the pinned Node, on Linux alone", func(t *testing.T) {
			t.Parallel()

			dir, bin := appFixture(t, "v99.0.0")
			appendChange(t, dir, input)

			// THE APP IS NEVER BUILT ON THE DEVELOPMENT MAC (CLAUDE.md): off Linux it is said unchecked.
			if runtime.GOOS != "linux" {
				code, out := runVerify(t, dir, bin)
				wantVerify(t, out, code, 0, "or this is not Linux, so the app's gate was NOT checked here")

				return
			}

			code, out := runVerify(t, dir, bin)
			wantVerify(t, out, code, 0, "what the app is built from changed (1 files)", "fixture app checked check")

			code, out = runVerify(t, dir, bin, "FAKE_APP_STATUS=1")
			wantVerify(t, out, code, 1, "fixture app checked check", "FAILED: app")
		})
	}

	t.Run("without the pinned Node the app's gate is said unchecked, or fails where it is required", func(t *testing.T) {
		t.Parallel()

		dir, bin := appFixture(t, "v1.0.0")
		hookWrite(t, dir, "app/src/api/schema.ts", "export {}\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 0, "Node v99.0.0 is not on PATH, or this is not Linux, so the app's gate was NOT checked here")

		if strings.Contains(out, "fixture app checked") {
			t.Errorf("the app's gate ran under another Node:\n%s", out)
		}

		code, out = runVerify(t, dir, bin, "VERIFY_REQUIRE_APP=1")
		wantVerify(t, out, code, 1, "FAILED: app (Node v99.0.0 is not on PATH, or this is not Linux")
	})

	t.Run("a change the app is not built from runs no app gate", func(t *testing.T) {
		t.Parallel()

		for _, change := range []string{"docs/index.rst", "app/embed.go"} {
			dir, bin := appFixture(t, "v99.0.0")
			if change == "app/embed.go" {
				hookWrite(t, dir, change, "package app\n")
			} else {
				appendChange(t, dir, change)
			}

			code, out := runVerify(t, dir, bin, "VERIFY_REQUIRE_APP=1")
			wantVerify(t, out, code, 0)

			if strings.Contains(out, "fixture app checked") || strings.Contains(out, "what the app is built from") {
				t.Errorf("a change to %s ran the app's gate:\n%s", change, out)
			}
		}
	})

	t.Run("a docs build that fails fails the verify", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookWrite(t, dir, "docs/index.rst", "Fixture\n=======\n\nMore.\n")

		code, out := runVerify(t, dir, bin, "FAKE_DOCS_STATUS=1")
		wantVerify(t, out, code, 1, "fixture docs built", "FAILED: docs")
	})

	t.Run("a deleted package still builds the module that imported it", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		hookGit(t, dir, "rm", "-q", "-r", "g")
		hookGit(t, dir, "commit", "-q", "-m", "drop g")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "g holds no Go file any more", "go build ./...",
			"FAILED: the root module: build or tidy")
	})

	t.Run("a checkout path holding glob syntax is refused before lint", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixtureNamed(t, "billet[2]")
		hookWrite(t, dir, "e/e.go", "package e\n\nfunc E() int { return 2 }\n")

		code, out := runVerify(t, dir, bin)
		wantVerify(t, out, code, 1, "contains glob syntax", "FAILED: golangci-lint (checkout path)")

		if got := recorded(t, bin, "golangci-lint"); got != "" {
			t.Errorf("golangci-lint ran from a glob path: %q", got)
		}
	})

	t.Run("no merge base is could-not-tell", func(t *testing.T) {
		t.Parallel()

		dir, bin := verifyFixture(t)
		code, out := runVerify(t, dir, bin, "VERIFY_BASE=refs/remotes/origin/absent")
		wantVerify(t, out, code, 2, "could not tell what changed")
	})
}
