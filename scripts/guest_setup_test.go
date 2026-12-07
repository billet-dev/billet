package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A WORKSPACE FROM THE BASE GOLDEN RUNS ITS REPOSITORY'S SETUP AS A UNIT OF ITS OWN (#1588),
// only when its host asked with workspace-setup, once its checkout is mounted, recorded as
// asked before its unit starts and --no-block, so nothing waits on it; a unit that does not
// start is recorded as not started; a guest without billet, a workspace with no checkout, or a
// host that asked none runs nothing. Executed against a fetch, a billet and a systemd-run that
// record what each was asked.
func TestTheWorkspaceAgentRunsItsRepositorysSetup(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_SETUP")

	for _, tc := range []struct {
		name       string
		noBillet   bool
		noCheckout bool
		asked      string
		startFails bool
		// failOnce answers the first read as one that got no answer.
		failOnce bool
		want     []string
	}{
		{name: "asked", asked: "1", want: []string{"billet guest setup asked",
			"systemd-run --unit=billet-setup.service --collect --quiet --no-block BILLET guest setup run", "after"}},
		{name: "a unit that does not start", asked: "1", startFails: true, want: []string{"billet guest setup asked",
			"systemd-run --unit=billet-setup.service --collect --quiet --no-block BILLET guest setup run",
			"billet guest setup asked --not-started", "after"}},
		{name: "a read that got no answer", asked: "1", failOnce: true, want: []string{"remint",
			"billet guest setup asked",
			"systemd-run --unit=billet-setup.service --collect --quiet --no-block BILLET guest setup run", "after"}},
		{name: "not asked", asked: "", want: []string{"after"}},
		{name: "withdrawn", asked: "withdrawn", want: []string{"after"}},
		{name: "no billet in the guest", asked: "1", noBillet: true, want: []string{"after"}},
		{name: "no checkout mounted", asked: "1", noCheckout: true, want: []string{"after"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")

			billet := filepath.Join(dir, "billet")
			if !tc.noBillet {
				if err := forkSafeWriteFile(billet, []byte("#!/bin/sh\necho \"billet $*\" >>\"$CALLS\"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			mounted := filepath.Join(dir, "work", "acme", "web")
			if tc.noCheckout {
				mounted = ""
			}

			script := `set -euo pipefail
log() { echo "billet-agent: $*" >&2; }
fetch() {
	[ "$1" = workspace-setup ] || return 1
	if [ -n "$FAIL_ONCE" ] && [ ! -e "$CALLS.failed" ]; then
		: >"$CALLS.failed"
		return 1
	fi
	[ -n "$ASKED" ] || return 3
	if [ "$ASKED" = withdrawn ]; then printf ''; return 0; fi
	printf '%s' "$ASKED"
}
remint() { echo remint >>"$CALLS"; }
sleep() { :; }
systemd-run() {
	echo "systemd-run $*" >>"$CALLS"
	return "$START"
}
workspace_checkout=$MOUNTED
` + block + `
echo after >>"$CALLS"
`

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "GUEST_BILLET="+billet, "MOUNTED="+mounted,
				"ASKED="+tc.asked, "FAIL_ONCE="+map[bool]string{false: "", true: "1"}[tc.failOnce], "START="+map[bool]string{false: "0", true: "1"}[tc.startFails])

			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the block failed the workspace's branch: %v\n%s", err, out)
			}

			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}

			got := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(raw), billet, "BILLET")), "\n")
			if !slices.Equal(got, tc.want) {
				t.Errorf("the block asked %q, want %q", got, tc.want)
			}
		})
	}
}
