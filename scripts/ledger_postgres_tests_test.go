package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// THE POSTGRESQL LEDGER SUITE RUNS WHAT IS LISTED, BY NAME, AND NOTHING LESS (#2414): the listed tests and no other
// are asked for, with the caller's flags; one that skipped or did not run fails the run though go test exited 0, as
// do a failed test, an empty list and no server.
func TestTheLedgersPostgresTestsRunByNameAndMustPass(t *testing.T) {
	t.Parallel()

	const (
		hadA  = "    a_test.go:9: TestA has a PostgreSQL ledger\\n"
		hadB  = "        b_test.go:9: TestB has a PostgreSQL ledger\\n"
		passA = "--- PASS: TestA (0.10s)\\n" + hadA
		passB = "--- PASS: TestB (0.20s)\\n" + hadB
	)

	for what, c := range map[string]struct {
		list, output, exit, dsn string
		code                    int
		want                    string
	}{
		"both pass":                    {"# why\nTestA\n\nTestB\n", passA + passB, "0", "postgres://x", 0, "all 2 passed"},
		"one skipped":                  {"TestA\nTestB\n", passA + "--- SKIP: TestB (0.00s)\\n", "0", "postgres://x", 1, "TestB did not pass"},
		"one is gone":                  {"TestA\nTestB\n", passA, "0", "postgres://x", 1, "TestB did not pass"},
		"only a longer name ran":       {"TestA\n", "--- PASS: TestAB (0.10s)\\n", "0", "postgres://x", 1, "TestA did not pass"},
		"only its subtest passed":      {"TestA\n", "    --- PASS: TestA/sub (0.10s)\\n", "0", "postgres://x", 1, "TestA did not pass"},
		"the last line has no newline": {"TestA\nTestB", passA, "0", "postgres://x", 1, "TestB did not pass"},
		"one never had a server": {"TestA\nTestB\n", passA + "--- PASS: TestB (0.20s)\\n", "0", "postgres://x", 1,
			"TestB passed without a PostgreSQL ledger"},
		"a subtest skipped": {"TestA\nTestB\n", passA + passB + "    --- SKIP: TestB/pg (0.00s)\\n", "0", "postgres://x", 1,
			"the tests above skipped"},
		"a pass only in what a test said": {"TestA\nTestB\n", passA + hadB + "said --- PASS: TestB (0.10s)\\n", "0",
			"postgres://x", 1, "TestB did not pass"},
		"go test failed": {"TestA\nTestB\n", passA + passB, "1", "postgres://x", 1, ""},
		"an empty list":  {"# nothing\n", "", "0", "postgres://x", 1, "names no test"},
		"no server":      {"TestA\n", passA, "0", "", 1, "names no server"},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			for _, dir := range []string{"scripts", "bin", "internal/state/testdata"} {
				if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			script := filepath.Join(root, "scripts", "ledger-postgres-tests.sh")
			writeExecutable(t, script, readFile(t, "ledger-postgres-tests.sh"))

			if err := os.WriteFile(filepath.Join(root, "internal", "state", "testdata", "postgres-tests.txt"), []byte(c.list),
				0o600); err != nil {
				t.Fatal(err)
			}

			asked := filepath.Join(root, "asked")
			writeExecutable(t, filepath.Join(root, "bin", "go"),
				"#!/bin/sh\nprintf '%s\\n' \"$*\" >'"+asked+"'\nprintf '%b' '"+c.output+"'\nexit "+c.exit+"\n")

			cmd := exec.CommandContext(t.Context(), "bash", script, "-race", "-timeout", "20m")
			cmd.Env = append(os.Environ(), "PATH="+filepath.Join(root, "bin")+":"+os.Getenv("PATH"),
				"BILLET_TEST_POSTGRES_DSN="+c.dsn)

			out, err := cmd.CombinedOutput()
			if code := cmd.ProcessState.ExitCode(); code != c.code || !strings.Contains(string(out), c.want) {
				t.Fatalf("exit %d (%v), want %d saying %q:\n%s", code, err, c.code, c.want, out)
			}

			// A TEST THAT PASSED IS NEVER NAMED AS ONE THAT DID NOT, so a refusal above is the other test's.
			if strings.Contains(c.output, passA) && strings.Contains(string(out), "TestA did not pass") {
				t.Errorf("TestA passed and is reported as not:\n%s", out)
			}

			if what != "both pass" {
				return
			}

			if got, want := strings.TrimSpace(readFile(t, asked)),
				"test -v -count=1 -run ^(TestA|TestB)$ -race -timeout 20m ./internal/state/"; got != want {
				t.Errorf("go was asked %q, want %q", got, want)
			}
		})
	}
}
