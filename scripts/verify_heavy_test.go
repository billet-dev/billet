package scripts_test

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// EVERY TIMING-SENSITIVE PACKAGE EXISTS, and holds tests: verify-changed.sh sets a
// changed package aside for the heavy lock only by the directory scripts/verify-heavy.tsv
// names, so a package renamed or moved would be tested in a gate slot again with
// nothing to say so.
func TestEveryTimingSensitivePackageExists(t *testing.T) {
	t.Parallel()

	f, err := os.Open("verify-heavy.tsv")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = f.Close() })

	seen := map[string]int{}
	n := 0
	scan := bufio.NewScanner(f)

	for scan.Scan() {
		n++
		line := scan.Text()

		if trimmed := strings.TrimSpace(line); trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		dir, why, ok := strings.Cut(line, "\t")
		if !ok || dir == "" || strings.TrimSpace(why) == "" || strings.Contains(why, "\t") {
			t.Errorf("verify-heavy.tsv line %d is not a package directory, a tab and a reason: %q", n, line)

			continue
		}

		if filepath.IsAbs(dir) || strings.HasPrefix(dir, ".") || strings.HasSuffix(dir, "/") || filepath.Clean(dir) != dir {
			t.Errorf("verify-heavy.tsv line %d names %q, not a directory as the go tool names it back (no ./, no trailing /)", n, dir)

			continue
		}

		if first, ok := seen[dir]; ok {
			t.Errorf("verify-heavy.tsv names %s on lines %d and %d", dir, first, n)
		}

		seen[dir] = n

		tests, err := filepath.Glob(filepath.Join("..", filepath.FromSlash(dir), "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}

		if len(tests) == 0 {
			t.Errorf("verify-heavy.tsv line %d names %s, which holds no test file; a package moved or renamed would be tested outside the lock", n, dir)
		}

		for up := dir; up != "."; up = filepath.Dir(up) {
			if _, err := os.Stat(filepath.Join("..", filepath.FromSlash(up), "go.mod")); err == nil {
				t.Errorf("verify-heavy.tsv line %d names %s, in the module at %s; verify-changed.sh sets aside the root module's packages alone", n, dir, up)
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
		}
	}

	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}

	if len(seen) == 0 {
		t.Error("verify-heavy.tsv names no package, so premerge.sh tests nothing under the heavy lock")
	}
}

// heavyProbeTest is a fixture package's test that appends to HEAVY_LOG its package's
// name and whether the lock HEAVY_PROBE names was held while it ran, as a shared flock -n
// says (so two probes running side by side never see each other), and fails when
// HEAVY_FAIL names its package or when it inherited verify's own VERIFY_HEAVY_LOCK or
// VERIFY_HEAVY_WAIT.
func heavyProbeTest(pkg string) string {
	return "package " + pkg + `

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
)

func TestProbe(t *testing.T) {
	for _, name := range []string{"VERIFY_HEAVY_LOCK", "VERIFY_HEAVY_WAIT", "VERIFY_RACE"} {
		if value, ok := os.LookupEnv(name); ok {
			t.Fatalf("fixture: ` + pkg + ` inherited %s=%s", name, value)
		}
	}
	held := false
	err := exec.Command("flock", "-s", "-n", "-E", "75", os.Getenv("HEAVY_PROBE"), "true").Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 75 {
		held = true
	} else if err != nil {
		t.Fatal(err)
	}
	log, err := os.OpenFile(os.Getenv("HEAVY_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	if _, err := fmt.Fprintf(log, "` + pkg + ` held=%v\n", held); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("HEAVY_FAIL") == "` + pkg + `" {
		t.Fatal("fixture: ` + pkg + ` failed under the lock")
	}
}
`
}

// THE TIMING-SENSITIVE PACKAGES ARE TESTED UNDER THEIR LOCK, AND ONLY THEY: where
// VERIFY_HEAVY_LOCK names a lock, a changed package scripts/verify-heavy.tsv lists is
// tested last under it, every other one outside it as before; a lock held past
// VERIFY_HEAVY_WAIT tests none of them and fails; and a list that cannot be read
// fails, with every package tested as if there were none. Linux alone: the lock is
// flock's.
func TestVerifyTestsTheTimingSensitivePackagesUnderTheirLock(t *testing.T) {
	t.Parallel()

	if !lookPath("flock") {
		t.Skip("the timing-sensitive packages' lock is taken with flock, which this host does not have")
	}

	// fixture is a checkout whose base holds list as scripts/verify-heavy.tsv (none when
	// it is empty), and whose change is the packages b and h, each probing the lock.
	fixture := func(t *testing.T, list string) (dir, bin, lock, log string) {
		t.Helper()

		dir, bin = verifyFixture(t)
		if list != "" {
			hookWrite(t, dir, "scripts/verify-heavy.tsv", list)
		}
		hookWrite(t, dir, "scripts/race-shards.tsv", "other\tTestOther\n")
		hookGit(t, dir, "add", ".")
		hookGit(t, dir, "commit", "-q", "--allow-empty", "-m", "the list")
		hookGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")

		for _, pkg := range []string{"b", "h"} {
			hookWrite(t, dir, pkg+"/"+pkg+".go", "package "+pkg+"\n")
			hookWrite(t, dir, pkg+"/"+pkg+"_test.go", heavyProbeTest(pkg))
		}

		locks := t.TempDir()

		return dir, bin, filepath.Join(locks, "heavy.lock"), filepath.Join(locks, "log")
	}

	const heavyList = "# fixture\n\nh\tprobes the lock\n"

	probed := func(t *testing.T, log string) string {
		t.Helper()

		body, err := os.ReadFile(log)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}

		lines := strings.Split(strings.TrimSpace(string(body)), "\n")
		slices.Sort(lines)

		return strings.Join(lines, ",")
	}

	t.Run("a free lock is taken for the listed package alone", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, heavyList)
		code, out := runVerify(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "HEAVY_PROBE="+lock, "HEAVY_LOG="+log)
		wantVerify(t, out, code, 0, "$ go test -p 2 ./b\n", "timing-sensitive (scripts/verify-heavy.tsv), so tested under "+lock+": ./h",
			"$ flock -o -n -E 75 "+lock+" go test -p 2 ./h\n", "every check that ran passed")

		if strings.Contains(out, "waiting for it") {
			t.Errorf("a free lock was waited for:\n%s", out)
		}

		if got, want := probed(t, log), "b held=false,h held=true"; got != want {
			t.Errorf("the probes said %q, want %q\n%s", got, want, out)
		}
	})

	t.Run("a test that fails under the lock fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, heavyList)
		code, out := runVerify(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "HEAVY_PROBE="+lock, "HEAVY_LOG="+log, "HEAVY_FAIL=h")
		wantVerify(t, out, code, 1, "fixture: h failed under the lock",
			"FAILED: go test of the timing-sensitive packages, under "+lock)

		if got, want := probed(t, log), "b held=false,h held=true"; got != want {
			t.Errorf("the probes said %q, want %q\n%s", got, want, out)
		}
	})

	t.Run("without a lock named, the list is not read and every package is tested together", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, "not a list\n")

		code, out := runVerify(t, dir, bin, "HEAVY_PROBE="+lock, "HEAVY_LOG="+log)
		wantVerify(t, out, code, 0, "$ go test -p 2 ./b ./h\n")

		if strings.Contains(out, "timing-sensitive") {
			t.Errorf("a run with no lock named set a package aside for one:\n%s", out)
		}

		if got, want := probed(t, log), "b held=false,h held=false"; got != want {
			t.Errorf("the probes said %q, want %q\n%s", got, want, out)
		}
	})

	t.Run("a lock held past the wait tests none of them, and fails", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, heavyList)

		holder := exec.CommandContext(holderContext(t), "flock", lock, "sleep", "600")
		inGroup(holder)

		if err := holder.Start(); err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			if err := syscall.Kill(-holder.Process.Pid, syscall.SIGKILL); err != nil {
				t.Errorf("end the lock's holder: %v", err)
			}

			if err := holder.Wait(); err == nil {
				t.Error("the lock's holder ended on its own before the test ended it")
			}
		})

		for deadline := time.Now().Add(10 * time.Second); !lockHeld(t, lock); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the lock's holder took no lock within 10s")
			}
		}

		code, out := runVerify(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "VERIFY_HEAVY_WAIT=1", "HEAVY_PROBE="+lock,
			"HEAVY_LOG="+log)
		wantVerify(t, out, code, 1, "is held; waiting for it, at most 1 s", "so ./h were NOT tested",
			"FAILED: go test of the timing-sensitive packages (not tested: "+lock+" held past 1 s)")

		if got, want := probed(t, log), "b held=true"; got != want {
			t.Errorf("the probes said %q, want %q (b outside the lock, which the holder has, and h not at all)\n%s",
				got, want, out)
		}
	})

	t.Run("a list that cannot be read fails, and every package is still tested", func(t *testing.T) {
		t.Parallel()

		for name, list := range map[string]string{
			"missing":            "",
			"one field":          "h\n",
			"a ./ directory":     "./h\twhy\n",
			"a trailing /":       "h/\twhy\n",
			"a space in it":      "h \twhy\n",
			"a reason of spaces": "h\t  \n",
			"a //":               "x//h\twhy\n",
			"a .. component":     "x/../h\twhy\n",
		} {
			dir, bin, lock, log := fixture(t, list)

			code, out := runVerify(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "HEAVY_PROBE="+lock, "HEAVY_LOG="+log)
			wantVerify(t, out, code, 1, "$ go test -p 2 ./b ./h\n", "FAILED: scripts/verify-heavy.tsv (unreadable)")

			if got, want := probed(t, log), "b held=false,h held=false"; got != want {
				t.Errorf("%s: the probes said %q, want %q\n%s", name, got, want, out)
			}
		}
	})

	// A LOCK FREED DURING THE WAIT IS TAKEN, and the package tested under it: the holder
	// lets go only once verify says it is waiting, read from its output as it runs.
	t.Run("a lock freed during the wait is taken", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, heavyList)

		holder := exec.CommandContext(holderContext(t), "flock", lock, "sleep", "600")
		inGroup(holder)

		if err := holder.Start(); err != nil {
			t.Fatal(err)
		}

		released := false
		release := func() {
			if released {
				return
			}

			released = true

			if err := syscall.Kill(-holder.Process.Pid, syscall.SIGKILL); err != nil {
				t.Errorf("end the lock's holder: %v", err)
			}

			if err := holder.Wait(); err == nil {
				t.Error("the lock's holder ended on its own before the test ended it")
			}
		}
		t.Cleanup(release)

		for deadline := time.Now().Add(10 * time.Second); !lockHeld(t, lock); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the lock's holder took no lock within 10s")
			}
		}

		// A WAIT WELL INSIDE THE PACKAGE'S TIMEOUT, so a verify that never says it is
		// waiting fails this case rather than the whole package's run.
		cmd := verifyCommand(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "VERIFY_HEAVY_WAIT=120", "HEAVY_PROBE="+lock,
			"HEAVY_LOG="+log)

		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}

		cmd.Stdout = writer
		cmd.Stderr = writer

		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}

		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}

		var out strings.Builder

		lines := bufio.NewScanner(reader)
		for lines.Scan() {
			out.WriteString(lines.Text() + "\n")

			if strings.Contains(lines.Text(), "is held; waiting for it, at most 120 s") {
				release()
			}
		}

		// WHATEVER THE SCANNER LEFT is read to the end, so verify never blocks on a full
		// pipe, and a read that failed is said.
		if err := lines.Err(); err != nil {
			t.Errorf("read verify's output: %v", err)
		}

		if _, err := io.Copy(io.Discard, reader); err != nil {
			t.Errorf("drain verify's output: %v", err)
		}

		if err := reader.Close(); err != nil {
			t.Error(err)
		}

		code := 0
		if err := cmd.Wait(); err != nil {
			exit, ok := errors.AsType[*exec.ExitError](err)
			if !ok {
				t.Fatalf("run verify-changed.sh: %v\n%s", err, out.String())
			}

			code = exit.ExitCode()
		}

		if !released {
			t.Fatalf("verify never said it was waiting for the held lock\n%s", out.String())
		}

		wantVerify(t, out.String(), code, 0, "$ flock -o -w 120 -E 75 "+lock+" go test -p 2 ./h\n",
			"every check that ran passed")

		if got, want := probed(t, log), "b held=true,h held=true"; got != want {
			t.Errorf("the probes said %q, want %q (b while the holder had it, h under verify's own)\n%s",
				got, want, out.String())
		}
	})

	// A LOCK FLOCK CANNOT OPEN tests nothing under it, and says so rather than calling a
	// test that never ran a failure.
	t.Run("a lock that cannot be opened tests none of them, and fails", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, heavyList)
		lock = filepath.Join(lock, "no-such-directory", "heavy.lock")

		code, out := runVerify(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "HEAVY_PROBE="+filepath.Join(t.TempDir(), "probe"),
			"HEAVY_LOG="+log)
		wantVerify(t, out, code, 1, "so ./h were NOT tested",
			"FAILED: go test of the timing-sensitive packages (not tested: "+lock+" could not be taken)")

		if got, want := probed(t, log), "b held=false"; got != want {
			t.Errorf("the probes said %q, want %q\n%s", got, want, out)
		}
	})

	// THE RACE DETECTOR TAKES THE CHANGED PACKAGES AGAIN WHERE VERIFY_RACE ASKS (#2068):
	// every package tested above, the timing-sensitive one included, built with cgo and
	// -race, last and under the lock where one is named, outside it where none is. Each
	// package's raced_test.go runs only in a race build, so its line proves the build.
	raced := func(t *testing.T, dir string) {
		t.Helper()

		for _, pkg := range []string{"b", "h"} {
			hookWrite(t, dir, pkg+"/raced_test.go", "//go:build race\n\npackage "+pkg+`

import (
	"os"
	"testing"
)

func TestRaced(t *testing.T) {
	log, err := os.OpenFile(os.Getenv("HEAVY_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	if _, err := log.WriteString("`+pkg+` raced cgo=" + os.Getenv("CGO_ENABLED") + "\n"); err != nil {
		t.Fatal(err)
	}
}
`)
		}
	}

	t.Run("the race detector takes every package whose own Go changed again, under the lock", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, heavyList)
		raced(t, dir)

		code, out := runVerify(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "VERIFY_RACE=1", "HEAVY_PROBE="+lock, "HEAVY_LOG="+log)
		wantVerify(t, out, code, 0, "$ go test -p 2 ./b\n", "$ flock -o -n -E 75 "+lock+" go test -p 2 ./h\n",
			"the race detector, on the root module's packages whose own non-test Go changed: ./b ./h",
			"$ flock -o -n -E 75 "+lock+" env CGO_ENABLED=1 go test -race -timeout 35m -p 2 ./b ./h\n",
			"every check that ran passed")

		if got, want := probed(t, log), "b held=false,b held=true,b raced cgo=1,h held=true,h held=true,h raced cgo=1"; got != want {
			t.Errorf("the probes said %q, want %q (b outside the lock, h under it, then both raced under it)\n%s", got, want, out)
		}
	})

	// A PACKAGE WHOSE OWN NON-TEST GO DID NOT CHANGE IS NOT RACED (#2068): h's change here is
	// its test alone, as a migration or a query is internal/state's file alone, so h is
	// tested, under the lock, and only b is raced.
	t.Run("a package whose change is its tests alone is tested but not raced", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, heavyList)
		raced(t, dir)
		hookWrite(t, dir, "h/h.go", "package h\n")
		hookGit(t, dir, "add", "h/h.go")
		hookGit(t, dir, "commit", "-q", "-m", "h's code, on the base")
		hookGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")

		code, out := runVerify(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "VERIFY_RACE=1", "HEAVY_PROBE="+lock, "HEAVY_LOG="+log)
		wantVerify(t, out, code, 0, "$ flock -o -n -E 75 "+lock+" go test -p 2 ./h\n",
			"the race detector, on the root module's packages whose own non-test Go changed: ./b\n",
			"$ flock -o -n -E 75 "+lock+" env CGO_ENABLED=1 go test -race -timeout 35m -p 2 ./b\n",
			"every check that ran passed")

		if got, want := probed(t, log), "b held=false,b held=true,b raced cgo=1,h held=true"; got != want {
			t.Errorf("the probes said %q, want %q (h tested under the lock and never raced)\n%s", got, want, out)
		}
	})

	t.Run("a test the race detector fails fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, heavyList)
		raced(t, dir)
		hookWrite(t, dir, "b/race_fail_test.go", "//go:build race\n\npackage b\n\nimport \"testing\"\n\n"+
			"func TestRaceOnly(t *testing.T) { t.Fatal(\"fixture: b failed under the race detector\") }\n")

		code, out := runVerify(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "VERIFY_RACE=1", "HEAVY_PROBE="+lock, "HEAVY_LOG="+log)
		wantVerify(t, out, code, 1, "fixture: b failed under the race detector",
			"FAILED: go test -race of the changed packages, under "+lock)
	})

	// A PACKAGE scripts/race-shards.tsv LISTS IS RACED AS ITS TWO SHARDS (#2493), each a run
	// of its own under the lock, every test in exactly one, and the rest as before.
	t.Run("a listed package is raced as two shards", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, heavyList)
		raced(t, dir)
		hookWrite(t, dir, "scripts/race-shards.tsv", "# fixture\n\nh\tTestRaced\n")

		code, out := runVerify(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "VERIFY_RACE=1", "HEAVY_PROBE="+lock, "HEAVY_LOG="+log)
		wantVerify(t, out, code, 0, "env CGO_ENABLED=1 go test -race -timeout 35m -p 2 ./b\n",
			"./h does not fit one race run (scripts/race-shards.tsv), so it is raced as two shards",
			"race-shards.sh run run h env CGO_ENABLED=1 go test -race -timeout 35m -p 2\n",
			"race-shards.sh run skip h env CGO_ENABLED=1 go test -race -timeout 35m -p 2\n",
			"--- PASS: TestRaced (", "every check that ran passed")

		if got, want := probed(t, log), "b held=false,b held=true,b raced cgo=1,h held=true,h held=true,h raced cgo=1"; got != want {
			t.Errorf("the probes said %q, want %q (each of h's tests raced once, under the lock)\n%s", got, want, out)
		}
	})

	t.Run("a listed test that is gone fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, heavyList)
		raced(t, dir)
		hookWrite(t, dir, "scripts/race-shards.tsv", "h\tTestRaced\nh\tTestGone\n")

		code, out := runVerify(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "VERIFY_RACE=1", "HEAVY_PROBE="+lock, "HEAVY_LOG="+log)
		wantVerify(t, out, code, 1, "did not pass in h's run shard (renamed, gone or skipped): TestGone\n",
			"FAILED: go test -race of ./h's run shard, under "+lock)
	})

	t.Run("a failure in either shard fails the run", func(t *testing.T) {
		t.Parallel()

		for shard, listed := range map[string]string{"run": "TestRaceOnly", "skip": "TestRaced"} {
			dir, bin, lock, log := fixture(t, heavyList)
			raced(t, dir)
			hookWrite(t, dir, "scripts/race-shards.tsv", "h\t"+listed+"\n")
			hookWrite(t, dir, "h/race_fail_test.go", "//go:build race\n\npackage h\n\nimport \"testing\"\n\n"+
				"func TestRaceOnly(t *testing.T) { t.Fatal(\"fixture: h failed under the race detector\") }\n")

			code, out := runVerify(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "VERIFY_RACE=1", "HEAVY_PROBE="+lock, "HEAVY_LOG="+log)
			wantVerify(t, out, code, 1, "fixture: h failed under the race detector",
				"FAILED: go test -race of ./h's "+shard+" shard, under "+lock+"\n")
		}
	})

	// go test's OWN STATUS IS THE SHARD'S TOO: a race seen outside every test fails the run
	// with each listed test passed.
	t.Run("a shard whose tests pass and whose run fails fails the run", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, heavyList)
		raced(t, dir)
		hookWrite(t, dir, "scripts/race-shards.tsv", "h\tTestRaced\n")
		hookWrite(t, dir, "h/main_race_test.go", "//go:build race\n\npackage h\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\n"+
			"func TestMain(m *testing.M) {\n\tm.Run()\n\tos.Exit(66)\n}\n")

		code, out := runVerify(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "VERIFY_RACE=1", "HEAVY_PROBE="+lock, "HEAVY_LOG="+log)
		wantVerify(t, out, code, 1, "--- PASS: TestRaced (", "FAILED: go test -race of ./h's run shard, under "+lock)
	})

	t.Run("a list of shards that cannot be read fails, and every package is raced whole", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, heavyList)
		raced(t, dir)
		hookWrite(t, dir, "scripts/race-shards.tsv", "h TestRaced\n")

		code, out := runVerify(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "VERIFY_RACE=1", "HEAVY_PROBE="+lock, "HEAVY_LOG="+log)
		wantVerify(t, out, code, 1, "go test -race -timeout 35m -p 2 ./b ./h\n", "FAILED: scripts/race-shards.tsv (unreadable)\n")
	})

	t.Run("without a lock named, the race detector runs outside one", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, heavyList)
		raced(t, dir)

		code, out := runVerify(t, dir, bin, "VERIFY_RACE=1", "HEAVY_PROBE="+lock, "HEAVY_LOG="+log)
		wantVerify(t, out, code, 0, "$ env CGO_ENABLED=1 go test -race -timeout 35m -p 2 ./b ./h\n",
			"every check that ran passed")

		if got, want := probed(t, log), "b held=false,b held=false,b raced cgo=1,h held=false,h held=false,h raced cgo=1"; got != want {
			t.Errorf("the probes said %q, want %q\n%s", got, want, out)
		}
	})

	t.Run("without VERIFY_RACE, nothing is raced", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, heavyList)
		raced(t, dir)

		code, out := runVerify(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "HEAVY_PROBE="+lock, "HEAVY_LOG="+log)
		wantVerify(t, out, code, 0, "every check that ran passed")

		if strings.Contains(out, "-race") || strings.Contains(probed(t, log), "raced") {
			t.Errorf("a run without VERIFY_RACE raced:\n%s", out)
		}
	})

	t.Run("a VERIFY_RACE that is neither 1 nor empty fails, and races nothing", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, heavyList)
		raced(t, dir)

		code, out := runVerify(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "VERIFY_RACE=yes", "HEAVY_PROBE="+lock, "HEAVY_LOG="+log)
		wantVerify(t, out, code, 1, "VERIFY_RACE is 1 or empty: yes", "FAILED: VERIFY_RACE (neither 1 nor empty)")

		if strings.Contains(probed(t, log), "raced") {
			t.Errorf("a VERIFY_RACE of yes raced:\n%s", out)
		}
	})

	t.Run("a wait that is not a number of seconds fails", func(t *testing.T) {
		t.Parallel()

		dir, bin, lock, log := fixture(t, heavyList)
		code, out := runVerify(t, dir, bin, "VERIFY_HEAVY_LOCK="+lock, "VERIFY_HEAVY_WAIT=soon", "HEAVY_PROBE="+lock,
			"HEAVY_LOG="+log)
		wantVerify(t, out, code, 1, "VERIFY_HEAVY_WAIT is a number of seconds", "$ go test -p 2 ./b ./h\n")
	})
}
