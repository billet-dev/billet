package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// THE EXAMPLE ASKS THE METADATA SERVICE PAST ANY PROXY (#2618): its two functions, run as the
// prelude defines them, hand curl --noproxy with a star the shell did not expand.
func TestThePreludeAsksTheMetadataServiceWithNoProxy(t *testing.T) {
	t.Parallel()

	body, err := os.ReadFile("../ansible_collections/billet_dev/billet/examples/pool-host-prelude/prelude.sh")
	if err != nil {
		t.Fatal(err)
	}

	_, rest, begun := strings.Cut(string(body), "\nimds_token() {")
	functions, _, ended := strings.Cut(rest, "\n# A DOWNLOAD THAT STALLS")
	if !begun || !ended {
		t.Fatal("the prelude's metadata functions are not where this test reads them")
	}

	dir := t.TempDir()
	script := "set -euo pipefail\nwork=" + dir + "\ncd \"$work\"\n" +
		"curl() { printf '[%s]' \"$@\" >>\"$work/calls\"; echo >>\"$work/calls\"; }\n" +
		"imds_token() {" + functions + "\nimds_token; imds a-token instance-id\n"

	if out, err := exec.CommandContext(t.Context(), "bash", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("run the functions: %v\n%s", err, out)
	}

	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	if len(lines) != 2 {
		t.Fatalf("curl ran %d times, want the token's and the read's:\n%s", len(lines), calls)
	}

	for _, line := range lines {
		if !strings.Contains(line, "[--noproxy][*]") || !strings.Contains(line, "169.254.169.254") {
			t.Errorf("curl was asked without --noproxy '*': %s", line)
		}
	}
}
