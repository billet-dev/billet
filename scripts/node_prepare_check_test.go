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
// (BILLET_NODE_PREPARE_THROWAWAY=1) it refuses before it builds, installs or asks anything,
// and either one gets past the refusal. Executed with an environment built without either,
// since CI's own sets CI=true; and against a PATH whose go, sudo and ansible-playbook record
// any call and do nothing else, so a refusal that came after one of them is seen and a run
// past the refusal changes nothing.
func TestNodePrepareCheckRunsOnlyOnAThrowawayMachine(t *testing.T) {
	t.Parallel()

	script, err := filepath.Abs(filepath.Join("..", "ansible_collections", "junioryono", "billet", "tests",
		"node-prepare-check.sh"))
	if err != nil {
		t.Fatal(err)
	}

	refusal := "BILLET_NODE_PREPARE_THROWAWAY=1)"

	for name, c := range map[string]struct {
		env     []string
		refused bool
	}{
		"neither said":              {nil, true},
		"CI said otherwise":         {[]string{"CI=false"}, true},
		"throwaway said otherwise":  {[]string{"BILLET_NODE_PREPARE_THROWAWAY=yes"}, true},
		"CI":                        {[]string{"CI=true"}, false},
		"a machine named throwaway": {[]string{"BILLET_NODE_PREPARE_THROWAWAY=1"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")

			for _, tool := range []string{"go", "sudo", "ansible-playbook"} {
				stub := "#!/bin/sh\necho " + tool + " >>'" + calls + "'\n"
				if err := forkSafeWriteFile(filepath.Join(dir, tool), []byte(stub), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			cmd := exec.CommandContext(t.Context(), "/bin/sh", script)
			cmd.Env = append([]string{"PATH=" + dir + ":/usr/bin:/bin", "HOME=" + dir}, c.env...)

			out, err := cmd.CombinedOutput()

			// PAST THE REFUSAL, whatever the machine then says of itself (skipped off Linux, a
			// billet found, or the stubs run): only the refusal's words are judged.
			if !c.refused {
				if strings.Contains(string(out), refusal) {
					t.Fatalf("node-prepare-check with %v was refused: %v, %q", c.env, err, out)
				}

				return
			}

			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(out), refusal) {
				t.Fatalf("node-prepare-check with %v: %v, %q; want refused naming how to run it", c.env, err, out)
			}

			if raw, err := os.ReadFile(calls); err == nil {
				t.Fatalf("node-prepare-check with %v refused after calling %q", c.env, raw)
			}
		})
	}
}
