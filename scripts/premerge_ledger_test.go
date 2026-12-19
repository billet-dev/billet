package scripts_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// THE GATE ASKS VERIFY FOR THE RACE DETECTOR, whatever changed (#2068): verify races
// the changed packages it tests, so a change it tests nothing of races nothing.
func TestThePreMergeGateAsksVerifyForTheRaceDetector(t *testing.T) {
	t.Parallel()
	requireLockTool(t)

	root, remote, base := premergeFixture(t)
	record := filepath.Join(t.TempDir(), "race")

	code, out, _ := runPremerge(t, root, remote, []string{base}, "RACE_RECORD="+record, "VERIFY_RACE=")
	if code != 0 {
		t.Fatalf("premerge.sh exited %d\n%s", code, out)
	}

	body, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("verify recorded nothing of the race: %v\n%s", err, out)
	}

	if got := strings.TrimSpace(string(body)); got != "race=1" {
		t.Errorf("verify was handed %q, want race=1", got)
	}
}

// THE LEDGER IS TESTED AGAINST A THROWAWAY POSTGRESQL WHEN IT CHANGED (#2068), and only
// then: a container of CI's image with CI's max_locks_per_transaction and
// vacuum_truncate on a loopback port Docker picks, internal/state with its DSN and
// internal/alloc on the PostgreSQL ledger,
// as CI's test-postgres job runs them, and the container removed after, whether the tests
// passed or not; a Docker that cannot start it fails the step and tests nothing.
func TestThePreMergeGateTestsTheLedgerOnPostgreSQLWhenItChanged(t *testing.T) {
	t.Parallel()
	requireLockTool(t)

	const dsn = "postgres://billet:billet@127.0.0.1:54329/billet?sslmode=disable"

	ledgerSteps := func(steps []string) []string {
		var got []string

		for _, s := range steps {
			if strings.HasPrefix(s, "docker") || strings.HasPrefix(s, "go dsn=") {
				got = append(got, s)
			}
		}

		return got
	}

	containerOf := func(t *testing.T, run string) string {
		t.Helper()

		m := regexp.MustCompile(`\[--name\] \[(premerge-pg-\d+-\d+)\]`).FindStringSubmatch(run)
		if m == nil {
			t.Fatalf("the container was started without a premerge-pg name of the run's own: %s", run)
		}

		return m[1]
	}

	for _, changed := range []string{"internal/state/migrations/999_x.sql", "internal/state/queries/x.sql", "internal/alloc/x.go"} {
		t.Run("a change to "+changed, func(t *testing.T) {
			t.Parallel()

			root, remote, base := premergeFixture(t)
			hookWrite(t, root, changed, "changed\n")

			code, out, steps := runPremerge(t, root, remote, []string{base})
			if code != 0 {
				t.Fatalf("premerge.sh exited %d\n%s", code, out)
			}

			got := ledgerSteps(steps)
			if len(got) != 6 {
				t.Fatalf("the ledger's steps were\n%q\nwant a run, a readiness, a port, two tests and a removal\n%s", got, out)
			}

			name := containerOf(t, got[0])

			want := []string{
				"docker" + argv("run", "-d", "--rm", "--name", name, "--label", "billet-premerge=ledger", "-e", "POSTGRES_USER=billet",
					"-e", "POSTGRES_PASSWORD=billet", "-e", "POSTGRES_DB=billet", "-p", "127.0.0.1::5432", "postgres:18-alpine",
					"-c", "max_locks_per_transaction=1024", "-c", "vacuum_truncate=off"),
				"docker" + argv("exec", name, "pg_isready", "-q", "-h", "127.0.0.1", "-U", "billet", "-d", "billet"),
				"docker" + argv("port", name, "5432/tcp"),
				"go dsn=" + dsn + " ledger=" + argv("test", "-count=1", "-timeout", "35m", "./internal/state/"),
				"go dsn=" + dsn + " ledger=postgres" + argv("test", "-count=1", "-timeout", "20m", "./internal/alloc/"),
				"docker" + argv("rm", "-f", name),
			}
			if !slices.Equal(got, want) {
				t.Errorf("the ledger's steps were\n%q\nwant\n%q", got, want)
			}
		})
	}

	t.Run("a change elsewhere starts no PostgreSQL", func(t *testing.T) {
		t.Parallel()

		root, remote, base := premergeFixture(t)
		hookWrite(t, root, "internal/github/x.go", "changed\n")

		code, out, steps := runPremerge(t, root, remote, []string{base})
		if code != 0 {
			t.Fatalf("premerge.sh exited %d\n%s", code, out)
		}

		if got := ledgerSteps(steps); len(got) > 0 || !strings.Contains(out, "the ledger is not tested against PostgreSQL") {
			t.Errorf("a change outside the ledger ran %q\n%s", got, out)
		}
	})

	for _, pkg := range []string{"./internal/state/", "./internal/alloc/"} {
		t.Run("a failed test of "+pkg+" fails the step, and the container still goes", func(t *testing.T) {
			t.Parallel()

			root, remote, base := premergeFixture(t)
			hookWrite(t, root, "internal/state/x.go", "changed\n")

			code, out, steps := runPremerge(t, root, remote, []string{base}, "FAIL_LEDGER="+pkg)
			if code != 1 || !strings.Contains(out, "premerge:   the ledger on PostgreSQL") {
				t.Errorf("a failed ledger test of %s gave exit %d\n%s", pkg, code, out)
			}

			got := ledgerSteps(steps)
			if len(got) != 6 || got[len(got)-1] != "docker"+argv("rm", "-f", containerOf(t, got[0])) {
				t.Errorf("after a failed test of %s the ledger's steps were %q, want both tests and the removal", pkg, got)
			}
		})
	}

	t.Run("a container Docker cannot start fails the step and tests nothing", func(t *testing.T) {
		t.Parallel()

		root, remote, base := premergeFixture(t)
		hookWrite(t, root, "internal/state/x.go", "changed\n")

		code, out, steps := runPremerge(t, root, remote, []string{base}, "FAKE_DOCKER_RUN_FAIL=1")
		if code != 1 || !strings.Contains(out, "docker could not start postgres:18-alpine") ||
			!strings.Contains(out, "premerge:   the ledger on PostgreSQL") {
			t.Errorf("a container that could not start gave exit %d\n%s", code, out)
		}

		if got := ledgerSteps(steps); len(got) != 1 {
			t.Errorf("after a container that could not start the ledger's steps were %q, want its run alone", got)
		}
	})
}

// THE GATE'S POSTGRESQL IS CI'S: premerge.sh's pg_image is the image CI's test-postgres
// job serves its ledger tests from, so the two never answer for different servers.
func TestThePreMergeGatesPostgreSQLIsCIs(t *testing.T) {
	t.Parallel()

	var workflow struct {
		Jobs map[string]struct {
			Services map[string]struct {
				Image string `yaml:"image"`
			} `yaml:"services"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readFile(t, filepath.Join("..", ".github", "workflows", "ci.yml"))), &workflow); err != nil {
		t.Fatal(err)
	}

	ci := workflow.Jobs["test-postgres"].Services["postgres"].Image
	if ci == "" {
		t.Fatal("ci.yml's test-postgres job serves no postgres image")
	}

	m := regexp.MustCompile(`(?m)^pg_image=(\S+)$`).FindStringSubmatch(readFile(t, filepath.Join("gates", "premerge.sh")))
	if m == nil {
		t.Fatal("premerge.sh names no pg_image")
	}

	if m[1] != ci {
		t.Errorf("premerge.sh starts %s, and CI's test-postgres job serves %s", m[1], ci)
	}
}
