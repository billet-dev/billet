package host

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
)

// configOnlyBody is a control plane's config whose state directory and App key
// are paths nothing creates: a check that opened the ledger would make the one,
// and a check that read the key would fail on the other.
func configOnlyBody(dir, release string) string {
	return release + `server:
  listen: 127.0.0.1:7717
  state_dir: ` + filepath.Join(dir, "server") + `
  max_vcpu: 8
  max_memory: 32GiB
github:
  org: acme
  app_id: 7
  installation_id: 42
  private_key_path: ` + filepath.Join(dir, "absent.pem") + `
tiers:
  - label: billet-4vcpu
    provider: docker
    vcpu: 4
    memory: 16GiB
    image: ghcr.io/actions/actions-runner:latest
    trust: trusted
    runner_group: billet-trial
    workflows:
      - acme/repo/.github/workflows/ci.yml@refs/heads/main
`
}

// runConfigOnly runs `billet check` and answers what it printed to stdout; it
// fails the test on anything printed to stderr, which a refusal returns instead.
func runConfigOnly(t *testing.T, args ...string) (string, error) {
	t.Helper()

	var out, errOut bytes.Buffer

	err := Check(t.Context(), cli.Env{Stdout: &out, Stderr: &errOut, Getenv: func(string) string { return "" }}, args)
	if errOut.Len() > 0 {
		t.Fatalf("billet check %v wrote to stderr: %q", args, errOut.String())
	}

	return out.String(), err
}

func writeConfigOnly(t *testing.T, body string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "billet.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write the config: %v", err)
	}

	return path
}

// A VALID FILE IS SAID VALID, AND NOTHING ELSE IS TOUCHED: the state directory a
// full check would migrate a ledger into is still absent, and the App key it
// names, which a full check reads, does not exist.
func TestCheckConfigOnlyValidatesTheFileAlone(t *testing.T) {
	dir := t.TempDir()
	path := writeConfigOnly(t, configOnlyBody(dir, ""))

	out, err := runConfigOnly(t, "--config-only", "--config", path)
	if err != nil {
		t.Fatalf("a valid config was refused: %v\n%s", err, out)
	}

	if out != "config   "+path+": valid\n" {
		t.Fatalf("output = %q", out)
	}

	if _, err := os.Lstat(filepath.Join(dir, "server")); !os.IsNotExist(err) {
		t.Fatalf("the check touched the state directory: %v", err)
	}
}

// THE REFUSAL #1560 MET ON A REFERENCE DEPLOYMENT: a maintenance window with
// automatic rollouts off. The refusal is the error, in billet's own words.
func TestCheckConfigOnlyRefusesWhatBilletRefuses(t *testing.T) {
	dir := t.TempDir()
	path := writeConfigOnly(t, configOnlyBody(dir,
		"release:\n  automatic: false\n  maintenance_window:\n    start: \"02:00\"\n    end: \"04:00\"\n"))

	out, err := runConfigOnly(t, "--config-only", "--config", path)
	if err == nil {
		t.Fatalf("a config billet refuses was said valid:\n%s", out)
	}

	if !strings.Contains(err.Error(), "release.automatic is false, so nothing here starts one") {
		t.Fatalf("the refusal does not name its reason: %v", err)
	}

	if strings.Contains(out, "valid") {
		t.Fatalf("a refused config printed a verdict: %q", out)
	}
}

func TestCheckConfigOnlyRefusesAnUnreadableFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent.yaml")

	if _, err := runConfigOnly(t, "--config-only", "--config", path); err == nil ||
		!strings.Contains(err.Error(), "read config") {
		t.Fatalf("an absent file: %v", err)
	}
}

// A FULL CHECK'S FLAGS ARE REFUSED beside it, rather than one of them silently
// dropped.
func TestCheckConfigOnlyRefusesAFullChecksFlags(t *testing.T) {
	path := writeConfigOnly(t, configOnlyBody(t.TempDir(), ""))

	for _, flag := range []string{"--authorize", "--maintenance-probe", "--show-address"} {
		_, err := runConfigOnly(t, "--config-only", flag, "--config", path)
		if err == nil || !strings.Contains(err.Error(), "checks the file alone") || !strings.Contains(err.Error(), flag) {
			t.Fatalf("%s beside --config-only: %v", flag, err)
		}
	}

	// EVERY OTHER FLAG THE CHECK HAS, read from its own help rather than a list
	// kept beside it, so a flag added to the full check later is refused too.
	var help bytes.Buffer
	if err := Check(t.Context(), cli.Env{Stdout: &help, Stderr: io.Discard, Getenv: func(string) string { return "" }},
		[]string{"-h"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("billet check -h answered %v, not help", err)
	}

	var others int

	for _, m := range regexp.MustCompile(`(?m)^[ \t]+-([a-z-]+)(?:[ \t]+([a-z]+))?$`).FindAllStringSubmatch(help.String(), -1) {
		if m[1] == "config" || m[1] == "config-only" {
			continue
		}

		others++

		// WITH ITS VALUE ATTACHED, so a flag that takes one cannot swallow
		// --config: a value of the type its help names, "true" for a bool.
		value := map[string]string{"": "true", "duration": "1m", "string": "x"}[m[2]]
		if value == "" {
			t.Fatalf("--%s takes a %s, which this test gives no value of", m[1], m[2])
		}

		_, err := runConfigOnly(t, "--config-only", "--"+m[1]+"="+value, "--config", path)
		if err == nil || !strings.Contains(err.Error(), "checks the file alone") {
			t.Fatalf("--%s beside --config-only: %v", m[1], err)
		}
	}

	if others < 3 {
		t.Fatalf("the full check's help named %d other flags:\n%s", others, help.String())
	}
}

// THE CONTRACT THE HOST ROLE READS: `billet check -h` exits as help, not as an
// error, and prints the flag on a line of its own, one dash and an indent, on
// stdout (config-validate.yml matches exactly that line).
func TestCheckHelpNamesConfigOnlyOnALineOfItsOwn(t *testing.T) {
	var out, errOut bytes.Buffer

	err := Check(t.Context(), cli.Env{Stdout: &out, Stderr: &errOut, Getenv: func(string) string { return "" }},
		[]string{"-h"})
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("billet check -h answered %v, not help", err)
	}

	if !regexp.MustCompile(`(?m)^[ \t]+--?config-only([ \t]|$)`).MatchString(out.String()) {
		t.Fatalf("the help names no --config-only line:\n%s", out.String())
	}

	if errOut.Len() > 0 {
		t.Fatalf("billet check -h wrote to stderr: %q", errOut.String())
	}
}
