package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// preludeFunction is one of the prelude's functions, cut from the script as it ships.
func preludeFunction(t *testing.T, name string) string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("..", "ansible_collections", "billet_dev", "billet", "examples",
		"pool-host-prelude", "prelude.sh"))
	if err != nil {
		t.Fatal(err)
	}

	script := string(raw)

	start := strings.Index(script, name+"() {")
	if start < 0 {
		t.Fatalf("the prelude defines no %s function", name)
	}

	end := strings.Index(script[start:], "\n}\n")
	if end < 0 {
		t.Fatalf("the prelude's %s function does not end", name)
	}

	return script[start : start+end+3]
}

// AN ATTEMPT THAT FAILED SAYS HOW IT ENDED IN THE PULL'S LOG (#1536): cut off at its bound, killed
// after it, stopped, or with the pull's own error above; the attempts stop at the first that
// succeeds, and after ten that failed the unit fails. Run as the unit runs: the prelude's own start,
// its systemd-run a stub that runs what it is handed with no shell between, the script it wrote, and
// the pull's words read as they were quoted.
func TestThePreludesPullAttemptsSayHowEachEnded(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		statuses []string
		rc       int
		says     []string
		attempts int
	}{
		"cut off, then pulled": {
			statuses: []string{"124", "0"}, rc: 0, attempts: 2,
			says: []string{"prelude: image pull attempt 1 of 10 ended with status 124: cut off at its six-hour bound"},
		},
		"killed, stopped, refused, then pulled": {
			statuses: []string{"137", "143", "1", "0"}, rc: 0, attempts: 4,
			says: []string{
				"prelude: image pull attempt 1 of 10 ended with status 137: killed, after its bound or by a signal",
				"prelude: image pull attempt 2 of 10 ended with status 143: stopped by a signal",
				"prelude: image pull attempt 3 of 10 ended with status 1: the pull said why above",
			},
		},
		"every attempt failed": {
			statuses: []string{"1", "1", "1", "1", "1", "1", "1", "1", "1", "1", "0"}, rc: 1, attempts: 10,
			says: []string{"prelude: image pull attempt 10 of 10 ended with status 1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			work := filepath.Join(t.TempDir(), "a work dir")
			bin := t.TempDir()

			if err := os.Mkdir(work, 0o700); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(work, "statuses"), []byte(strings.Join(c.statuses, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			acceptance := filepath.Join(work, "image-acceptance.json")
			if err := os.WriteFile(acceptance, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}

			// TIMEOUT ANSWERS EACH ATTEMPT IN TURN, saying how many words it was given: the
			// attempt is what is judged, and a config path with a space is one word.
			fake := "#!/bin/sh\nn=$(cat \"$WORK/count\" 2>/dev/null || echo 0)\nn=$((n + 1))\n" +
				"echo \"$n\" >\"$WORK/count\"\necho \"attempt $n of $# words: $*\"\n" +
				"exit \"$(sed -n \"${n}p\" \"$WORK/statuses\")\"\n"
			if err := forkSafeWriteFile(filepath.Join(bin, "timeout"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}

			// SYSTEMD-RUN RUNS THE COMMAND IT IS HANDED, past its own options, as the unit does, and
			// fails what a shell would have to read.
			stub := "#!/bin/bash\nwhile [ \"${1#--}\" != \"$1\" ]; do\n\tcase $1 in --unit) shift ;; esac\n\tshift\ndone\n" +
				"[ \"$#\" -eq 2 ] && [ \"$1\" = /bin/bash ] || { echo \"systemd-run handed $*\"; exit 99; }\nexec \"$@\"\n"
			if err := forkSafeWriteFile(filepath.Join(bin, "systemd-run"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}

			if err := forkSafeWriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}

			script := preludeFunction(t, "pull_attempts") + preludeFunction(t, "pull_unit_script") +
				preludeFunction(t, "start_pull_unit") +
				"work=\"$WORK\"\nimage_acceptance=\"$ACCEPTANCE\"\n" +
				"pull=(billet images pull --config \"/etc/billet/my config.yaml\")\nstart_pull_unit\n" +
				"exit $?\n"

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "pull_retry_pause=0", "WORK=" + work,
				"ACCEPTANCE=" + acceptance}

			out, err := cmd.CombinedOutput()

			rc := 0

			var exit *exec.ExitError
			if errors.As(err, &exit) {
				rc = exit.ExitCode()
			} else if err != nil {
				t.Fatalf("run: %v\n%s", err, out)
			}

			if rc != c.rc {
				t.Fatalf("the unit exited %d, want %d:\n%s", rc, c.rc, out)
			}

			unit, err := os.ReadFile(filepath.Join(work, "image-unit.log"))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}

			if strings.Contains(string(unit), "systemd-run handed") {
				t.Fatalf("the unit was not started on its script alone: %s", unit)
			}

			log, err := os.ReadFile(filepath.Join(work, "image-pull.log"))
			if err != nil {
				t.Fatal(err)
			}

			for _, want := range c.says {
				if !strings.Contains(string(log), want) {
					t.Errorf("the pull's log does not say %q:\n%s", want, log)
				}
			}

			// EACH ATTEMPT RAN THE PULL ITSELF, bounded, its config path one word, its output in the log.
			ran := ": --kill-after=300 21600 billet images pull --config /etc/billet/my config.yaml"
			if got := strings.Count(string(log), "of 7 words"+ran); got != c.attempts {
				t.Errorf("the pull ran %d times as seven words, want %d:\n%s", got, c.attempts, log)
			}
		})
	}
}
