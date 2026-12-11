package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// preludePullAttempts is the prelude's pull_attempts function, cut from the script as it ships.
func preludePullAttempts(t *testing.T) string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("..", "ansible_collections", "junioryono", "billet", "examples",
		"pool-host-prelude", "prelude.sh"))
	if err != nil {
		t.Fatal(err)
	}

	script := string(raw)

	start := strings.Index(script, "pull_attempts() {")
	if start < 0 {
		t.Fatal("the prelude defines no pull_attempts function")
	}

	end := strings.Index(script[start:], "\n}\n")
	if end < 0 {
		t.Fatal("the prelude's pull_attempts function does not end")
	}

	return script[start : start+end+3]
}

// AN ATTEMPT THAT FAILED SAYS HOW IT ENDED IN THE PULL'S LOG (#1536): cut off at its bound, killed
// after it, or with the pull's own error above; the attempts stop at the first that succeeds, and
// after ten that failed the function fails. Run as the unit runs it: the function carried by
// declare -f into a bash -c of its own.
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
		"killed, then refused, then pulled": {
			statuses: []string{"137", "1", "0"}, rc: 0, attempts: 3,
			says: []string{
				"prelude: image pull attempt 1 of 10 ended with status 137: killed, after its bound or by a signal",
				"prelude: image pull attempt 2 of 10 ended with status 1: the pull said why above",
			},
		},
		"every attempt failed": {
			statuses: []string{"1", "1", "1", "1", "1", "1", "1", "1", "1", "1", "0"}, rc: 1, attempts: 10,
			says: []string{"prelude: image pull attempt 10 of 10 ended with status 1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			work := t.TempDir()
			bin := t.TempDir()

			// TIMEOUT ANSWERS EACH ATTEMPT IN TURN, and runs nothing: the attempt is what is judged.
			if err := os.WriteFile(filepath.Join(work, "statuses"), []byte(strings.Join(c.statuses, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			fake := "#!/bin/sh\nn=$(cat '" + work + "/count' 2>/dev/null || echo 0)\nn=$((n + 1))\n" +
				"echo \"$n\" >'" + work + "/count'\necho \"attempt $n: $*\"\nexit \"$(sed -n \"${n}p\" '" + work + "/statuses')\"\n"
			if err := forkSafeWriteFile(filepath.Join(bin, "timeout"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(work, "image-pull.cmd"), []byte("billet images pull --config /etc/billet/billet.yaml "), 0o600); err != nil {
				t.Fatal(err)
			}

			script := preludePullAttempts(t) + "\nbash -c \"$(declare -f pull_attempts)\nwork='" + work + "'\npull_retry_pause=0\npull_attempts\"\n"

			cmd := exec.Command("bash", "-c", script)
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "pull_retry_pause=0"}

			out, err := cmd.CombinedOutput()

			rc := 0
			if exit, ok := err.(*exec.ExitError); ok {
				rc = exit.ExitCode()
			} else if err != nil {
				t.Fatalf("run: %v\n%s", err, out)
			}

			if rc != c.rc {
				t.Fatalf("pull_attempts exited %d, want %d:\n%s", rc, c.rc, out)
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

			// EACH ATTEMPT RAN THE PULL ITSELF, bounded, its output in the log.
			if strings.Count(string(log), ": --kill-after=300 21600 billet images pull --config /etc/billet/billet.yaml") != c.attempts {
				t.Errorf("the pull ran %d times, want %d:\n%s",
					strings.Count(string(log), ": --kill-after=300 21600 billet images pull"), c.attempts, log)
			}
		})
	}
}
