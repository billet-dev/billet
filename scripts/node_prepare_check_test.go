package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// NODE-PREPARE-CHECK RUNS ONLY WHERE THE MACHINE IS SAID TO BE THROWAWAY: it converges
// the machine for real, so anywhere but CI (CI=true) or a machine named throwaway
// (BILLET_NODE_PREPARE_THROWAWAY=1) it refuses before it builds, installs or asks anything.
// Executed with an environment built without either, since CI's own sets CI=true; and
// against a PATH whose go, sudo and ansible-playbook record any call, so a refusal that came
// after one of them is seen.
func TestNodePrepareCheckRunsOnlyOnAThrowawayMachine(t *testing.T) {
	t.Parallel()

	script, err := filepath.Abs(filepath.Join("..", "ansible_collections", "junioryono", "billet", "tests",
		"node-prepare-check.sh"))
	if err != nil {
		t.Fatal(err)
	}

	for name, env := range map[string][]string{
		"neither said":             nil,
		"CI said otherwise":        {"CI=false"},
		"throwaway said otherwise": {"BILLET_NODE_PREPARE_THROWAWAY=yes"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")

			for _, tool := range []string{"go", "sudo", "ansible-playbook", "install"} {
				stub := "#!/bin/sh\necho " + tool + " >>'" + calls + "'\n"
				if err := forkSafeWriteFile(filepath.Join(dir, tool), []byte(stub), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			cmd := exec.CommandContext(t.Context(), "/bin/sh", script)
			cmd.Env = append([]string{"PATH=" + dir + ":/usr/bin:/bin", "HOME=" + dir}, env...)

			out, err := cmd.CombinedOutput()

			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 ||
				!strings.Contains(string(out), "BILLET_NODE_PREPARE_THROWAWAY=1") {
				t.Fatalf("node-prepare-check with %v: %v, %q; want refused naming how to run it", env, err, out)
			}

			if raw, err := os.ReadFile(calls); err == nil {
				t.Fatalf("node-prepare-check with %v refused after calling %q", env, raw)
			}
		})
	}
}
