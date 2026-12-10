package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// aptWrapperRun runs script, the template's configure-apt-mock.sh or billet's copy, with its
// install directory and the real tools it wraps moved into a temporary directory, whose
// apt-get answers as body says; then runs the apt-get wrapper it wrote, and returns that
// wrapper's exit status and what it wrote to its standard error.
func aptWrapperRun(t *testing.T, script, body string) (int, string) {
	t.Helper()

	src, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	bin, tools := filepath.Join(dir, "bin"), filepath.Join(dir, "tools")

	for _, d := range []string{bin, tools} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// ONLY THE PATHS MOVE: where the wrappers go and which tools they wrap. Every line the
	// wrapper runs is the script's.
	text := string(src)
	for from, to := range map[string]string{
		"prefix=/usr/local/bin": "prefix=" + bin,
		"for real_tool in /usr/bin/apt /usr/bin/apt-get /usr/bin/apt-key; do": "for real_tool in " + tools +
			"/apt " + tools + "/apt-get " + tools + "/apt-key; do",
	} {
		if strings.Count(text, from) != 1 {
			t.Fatalf("%s no longer names %q once", script, from)
		}

		text = strings.Replace(text, from, to, 1)
	}

	moved := filepath.Join(dir, "configure-apt-mock.sh")
	if err := forkSafeWriteFile(moved, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tool := range []string{"apt", "apt-get", "apt-key"} {
		if err := forkSafeWriteFile(filepath.Join(tools, tool), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if out, err := exec.CommandContext(t.Context(), "bash", moved).CombinedOutput(); err != nil {
		t.Fatalf("%s did not install its wrappers: %v\n%s", script, err, out)
	}

	var stderr strings.Builder

	cmd := exec.CommandContext(t.Context(), filepath.Join(bin, "apt-get"), "install", "--yes", "powershell")
	cmd.Stderr = &stderr

	err = cmd.Run()

	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, stderr.String()
	case errors.As(err, &exit):
		return exit.ExitCode(), stderr.String()
	default:
		t.Fatalf("run the wrapper: %v", err)

		return -1, ""
	}
}

// THE BUILD'S APT WRAPPERS EXIT WITH APT'S OWN STATUS IN BILLET'S COPY WHEN APT COULD NOT
// DOWNLOAD, as the template's do not: on 2026-12-07 (run 47749223283) apt-get could not
// download powershell, the template's wrapper exited 0, install-powershell.sh passed, and
// the next step failed on a pwsh never installed. An apt-get that fails as that one did
// fails its own step with its own status through billet's wrapper; one that succeeds, or
// fails otherwise, answers 0 as the template's does; and the template's own wrapper is
// run against the same download failure, so this holds the difference to exactly what it
// was made for.
func TestTheBuildsAptWrappersKeepAptsStatus(t *testing.T) {
	t.Parallel()

	const timedOut = `echo "E: Failed to fetch https://packages.microsoft.com/ubuntu/24.04/prod/pool/main/p/powershell/powershell_7.6.10-1.deb_amd64.deb  Connection timed out [IP: 13.107.213.70 443]" >&2
exit 100
`

	billet := filepath.Join(runnerImagesDir, "replacements", "configure-apt-mock.sh")
	upstream := filepath.Join(runnerImagesDir, "upstream", "images", "ubuntu", "scripts", "build",
		"configure-apt-mock.sh")

	if status, stderr := aptWrapperRun(t, billet, timedOut); status != 100 ||
		!strings.Contains(stderr, "Connection timed out") {
		t.Errorf("billet's wrapper answered a download that timed out with status %d and %q; want apt's 100 "+
			"and its error", status, stderr)
	}

	if status, _ := aptWrapperRun(t, billet, "exit 0\n"); status != 0 {
		t.Errorf("billet's wrapper answered an apt-get that succeeded with status %d, want 0", status)
	}

	// ANYTHING BUT A DOWNLOAD IS UPSTREAM'S, a 0: the template's install-ms-repos.sh runs a
	// dist-upgrade before configure-apt.sh sets Assume-Yes, which aborts at its prompt, and
	// a wrapper that kept that status failed every build at step 4 (v0.67.0, 2026-12-10).
	const aborted = `echo "Do you want to continue? [Y/n] Abort."
exit 1
`
	if status, _ := aptWrapperRun(t, billet, aborted); status != 0 {
		t.Errorf("billet's wrapper answered an apt-get that aborted at its prompt with status %d; want 0, as "+
			"the template's own wrapper answers it", status)
	}

	if status, _ := aptWrapperRun(t, upstream, timedOut); status != 0 {
		t.Errorf("the template's wrapper answered a failed download with status %d; it exited 0 when billet's "+
			"copy was made, so look at the copy again, and drop it if upstream now keeps the status", status)
	}
}
