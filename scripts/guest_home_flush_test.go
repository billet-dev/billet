package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const homeFlushUnitName = "billet-guest-home-flush.service"

// THE HOME'S FLUSHER (#1158) SHIPS AS A UNIT OF ITS OWN, root's, restarted whenever it ends and
// enabled nowhere, which only a workspace's agent starts, once and before the coding agent; the
// image's gate passes it as the build writes it.
func TestTheHomesFlusherShipsAsAUnitOfItsOwn(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("build-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(raw), "enable billet-guest-home-flush") {
		t.Error("the image enables the flusher, which only a workspace's agent starts")
	}

	const start = "systemctl start --no-block " + homeFlushUnitName

	if n := strings.Count(string(raw), start); n != 1 {
		t.Errorf("the build starts the flusher %d times, want once", n)
	}

	workspace := agentBlock(t, "BILLET_AGENT_WORKSPACE")
	if at, agent := strings.Index(workspace, start), strings.LastIndex(workspace, "start_agent"); at < 0 || agent < at {
		t.Errorf("the workspace's branch starts the flusher at %d and the agent at %d, want it first", at, agent)
	}

	good := builtUnit(t, homeFlushUnitName)

	gate := func(unit string, links []string, others map[string]string) string {
		return runUnitGate(t, "BILLET_GUEST_HOME_FLUSH_GATE", homeFlushUnitName, unit, links, others)
	}

	if got := gate(good, nil, nil); got != "PASS" {
		t.Errorf("the image gate answers %q for the unit the build writes, want PASS", got)
	}

	for name, tc := range map[string]struct {
		unit   string
		links  []string
		others map[string]string
	}{
		"no unit":              {},
		"another command":      {unit: strings.Replace(good, "home flush", "home unmount", 1)},
		"not always started":   {unit: strings.Replace(good, "Restart=always", "Restart=no", 1)},
		"an account":           {unit: good + "User=runner\n"},
		"a mount namespace":    {unit: good + "PrivateMounts=yes\n"},
		"installed":            {unit: good + "\n[Install]\nWantedBy=multi-user.target\n"},
		"wanted by a target":   {unit: good, links: []string{"multi-user.target.wants"}},
		"required by a target": {unit: good, links: []string{"workspace.target.requires"}},
		"a search that failed": {unit: good, links: []string{"no-lib"}},
		"a drop-in": {unit: good, others: map[string]string{
			homeFlushUnitName + ".d/user.conf": "[Service]\nUser=runner\n"}},
	} {
		if got := gate(tc.unit, tc.links, tc.others); got != "FAIL" {
			t.Errorf("the image gate answers %q for %s, want FAIL", got, name)
		}
	}
}

// A WORKSPACE'S START STARTS THE FLUSHER AND NEVER FAILS FOR IT: one that does not start, or a
// guest with no billet, is said or skipped and the start goes on.
func TestAWorkspaceStartsTheHomesFlusherAndNeverFailsForIt(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_HOME_FLUSH_START")
	start := "systemctl start --no-block " + homeFlushUnitName

	for name, tc := range map[string]struct {
		billet string
		status string
		asked  string
		said   string
	}{
		"started":         {billet: "/bin/sh", status: "0", asked: start + "\nafter", said: "started the home's flusher"},
		"does not start":  {billet: "/bin/sh", status: "1", asked: start + "\nafter", said: "did not start"},
		"no billet in it": {billet: "/nonexistent/billet", status: "0", asked: "after"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			calls := filepath.Join(t.TempDir(), "calls")
			cmd := exec.CommandContext(t.Context(), "bash", "-c", `set -euo pipefail
log() { echo "$*"; }
systemctl() { echo "systemctl $*" >>"$CALLS"; return "$START"; }
`+block+`
echo after >>"$CALLS"
`)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "GUEST_BILLET="+tc.billet, "START="+tc.status)

			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("the block failed the workspace's start: %v\n%s", err, out)
			}

			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}

			if got := strings.TrimSpace(string(raw)); got != tc.asked {
				t.Errorf("the block asked %q, want %q", got, tc.asked)
			}

			if !strings.Contains(string(out), tc.said) || (tc.said == "" && len(out) > 0) {
				t.Errorf("the block said %q, want %q", out, tc.said)
			}
		})
	}
}
