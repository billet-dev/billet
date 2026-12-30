package scripts_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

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

	for _, changed := range []string{"internal/state/migrations/999_x.sql", "internal/state/queries/x.sql", "internal/alloc/x.go",
		"internal/server/x_test.go"} {
		t.Run("a change to "+changed, func(t *testing.T) {
			t.Parallel()

			root, remote, base := premergeFixture(t)
			hookWrite(t, root, changed, "changed\n")

			volumes := t.TempDir()

			code, out, steps := runPremerge(t, root, remote, []string{base}, "VOLUMES="+volumes)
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
					"-c", "max_locks_per_transaction=1024", "-c", "vacuum_truncate=off", "-c", "max_connections=300"),
				"docker" + argv("exec", name, "pg_isready", "-q", "-h", "127.0.0.1", "-U", "billet", "-d", "billet"),
				"docker" + argv("port", name, "5432/tcp"),
				"go dsn=" + dsn + " ledger=" + argv("test", "-count=1", "-timeout", "35m", "./internal/state/"),
				"go dsn=" + dsn + " ledger=postgres" + argv("test", "-count=1", "-timeout", "35m", "./internal/alloc/", "./internal/server/"),
				"docker" + argv("rm", "-f", "-v", name),
			}
			if !slices.Equal(got, want) {
				t.Errorf("the ledger's steps were\n%q\nwant\n%q", got, want)
			}

			if left, err := os.ReadDir(volumes); err != nil || len(left) != 0 {
				t.Errorf("the finished gate left %d volumes (%v)", len(left), err)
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
			if len(got) != 6 || got[len(got)-1] != "docker"+argv("rm", "-f", "-v", containerOf(t, got[0])) {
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

		if got := ledgerSteps(steps); len(got) != 2 || got[1] != "docker"+argv("rm", "-f", "-v", containerOf(t, got[0])) {
			t.Errorf("after a container that could not start the ledger's steps were %q, want its run and its removal", got)
		}
	})
}

// A GATE THAT IS INTERRUPTED LEAVES NO DATABASE EITHER, whether its container was starting
// or its tests were running: the signal reaches the whole run, as a terminal's or a
// session's end does, and the gate's last act removes the container and its volume, one
// Docker made only after its client had gone included ("late"). The stand-in for go dies of
// a SIGINT; the real one ends its tests and exits, so a gate may go on to its next step.
func TestAnInterruptedPreMergeGateLeavesNoVolume(t *testing.T) {
	t.Parallel()
	requireLockTool(t)

	for _, at := range []string{"docker", "late", "go"} {
		for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
			t.Run(sig.String()+" during "+at, func(t *testing.T) {
				t.Parallel()

				root, remote, base := premergeFixture(t)
				hookWrite(t, root, "internal/state/x.go", "changed\n")

				hung := filepath.Join(t.TempDir(), "hung")
				volumes := t.TempDir()

				var out strings.Builder

				cmd, _ := premergeCommand(t, root, remote, []string{base}, "HANG_LEDGER="+at, "HUNG="+hung, "VOLUMES="+volumes)
				cmd.Stdout, cmd.Stderr = &out, &out
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				cmd.WaitDelay = time.Minute

				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}

				ended := make(chan error, 1)
				go func() { ended <- cmd.Wait() }()

				for there := false; !there; {
					select {
					case err := <-ended:
						t.Fatalf("the gate ended before it was interrupted: %v\n%s", err, out.String())
					case <-time.After(20 * time.Millisecond):
						_, err := os.Stat(hung)
						there = err == nil
					}
				}

				made := func() bool {
					_, err := os.Stat(hung + ".made")
					return at != "late" || err == nil
				}

				if left, err := os.ReadDir(volumes); at != "late" && (err != nil || len(left) != 1) {
					t.Fatalf("the gate's container made %d volumes (%v), want one", len(left), err)
				}

				if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
					t.Fatal(err)
				}

				<-ended

				// THE GATE INSIDE THE SLOT'S LOCK may outlive the one that was waited for.
				var left []os.DirEntry

				for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
					var err error
					if left, err = os.ReadDir(volumes); err != nil {
						t.Fatal(err)
					}

					if made() && len(left) == 0 || time.Now().After(deadline) {
						break
					}
				}

				if !made() {
					t.Fatal("the late container was never made")
				}

				if len(left) != 0 {
					t.Errorf("the interrupted gate left the volume of %s", left[0].Name())
				}
			})
		}
	}
}

// NO SCRIPT REMOVES A CONTAINER AND KEEPS ITS VOLUMES: `docker rm` leaves what the image
// declared, which nothing here keeps on purpose; what a script keeps, it mounts by path.
func TestEveryContainerAScriptRemovesTakesItsVolumes(t *testing.T) {
	t.Parallel()

	removal := regexp.MustCompile(`\bdocker (?:container )?rm\b[^|&;\n]*`)
	volumes := regexp.MustCompile(` (?:-[a-z]*v[a-z]*|--volumes)\b`)
	seen := 0

	err := filepath.WalkDir(".", func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".sh" {
			return err
		}

		for i, line := range strings.Split(readFile(t, path), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}

			for _, rm := range removal.FindAllString(line, -1) {
				seen++

				if !volumes.MatchString(rm) {
					t.Errorf("%s:%d keeps the container's volumes: %s", path, i+1, rm)
				}
			}
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if seen < 7 {
		t.Errorf("the walk found %d removals, and the scripts had more when it was written", seen)
	}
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
