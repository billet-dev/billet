//go:build linux

package egress

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// nodeEgressStateDir is where a packaged node keeps its egress state, which its exclusion's
// record names.
const nodeEgressStateDir = "/var/lib/billet/node/egress"

// A SECOND EGRESS HOST BESIDE A RUNNING NODE IS REFUSED, NAMES THE NODE AND CHANGES NOTHING (#1300):
// #1197's exclusion proved on a production host's own namespace, beside the node whose guests
// depend on its tables, where TestRealEgressExclusionRefusesASecondHost proves it only in a sandbox.
//
// IT CAN WRITE NOTHING, WHATEVER IT MEETS. It builds nothing unless the exclusion is held by the
// running billet-node's own process with the packaged state directory; its host refuses every
// takeover (refuseTakeover), so a take that succeeded writes no record, no table and no sweep,
// all of which come after that answer; a host that is not ready never reads or judges the tables;
// and its nft runner refuses any write while it holds no exclusion (#1297). What it proves is the
// whole ruleset and the exclusion's records byte for byte the same after as before, and the
// holder still the node.
//
// Opt-in, as root, on a host whose packaged node runs: BILLET_TEST_EGRESS_BESIDE_NODE=1.
func TestRealEgressExclusionRefusesBesideTheNode(t *testing.T) {
	if os.Getenv("BILLET_TEST_EGRESS_BESIDE_NODE") != "1" {
		t.Skip("set BILLET_TEST_EGRESS_BESIDE_NODE=1, as root, beside a running packaged node")
	}

	if os.Geteuid() != 0 {
		t.Skip("not root: the exclusion lives under /run/billet/locks and the tables are the kernel's")
	}

	nodePID := billetNodeMainPID(t)

	// THE GUARD, BEFORE ANYTHING IS BUILT: held, and by the running node.
	state, err := LookAtExclusion()
	if err != nil || !state.Held || state.Holder.PID != nodePID || state.Holder.StateDir != nodeEgressStateDir {
		t.Skipf("the exclusion is not held by the running billet-node (pid %d with %s): %+v, %v; nothing built",
			nodePID, nodeEgressStateDir, state, err)
	}

	t.Logf("MEASURED before: the exclusion is held by %s", state.Holder)

	path, err := ExclusionPath()
	if err != nil {
		t.Fatal(err)
	}

	records := func() string {
		t.Helper()

		var b strings.Builder

		for _, p := range []string{HolderPath(path), HolderIDPath(path)} {
			raw, err := os.ReadFile(p)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("read %s: %v", p, err)
			}

			b.WriteString(p + "\n" + string(raw) + "\n")
		}

		return b.String()
	}

	rulesBefore, recordsBefore := wholeRuleset(t), records()

	h := NewHost(t.TempDir(), slog.Default())
	h.refuseTakeover = true

	t.Cleanup(h.Close)

	h.Prepare(t.Context())

	err = h.Ready()
	if !errors.Is(err, ErrExclusionHeld) || errors.Is(err, errTakeoverRefused) {
		t.Fatalf("the second host's readiness = %v, want the exclusion held by the node", err)
	}

	if !strings.Contains(err.Error(), "pid "+strconv.Itoa(nodePID)) || !strings.Contains(err.Error(), nodeEgressStateDir) {
		t.Fatalf("the refusal does not name the node: %v", err)
	}

	t.Logf("MEASURED: the second host was refused: %v", err)

	// WITH NO LIST: a recovery of a host that does not own the tables judges nothing.
	h.Reconcile(t.Context(), nil)

	if h.Owns() {
		t.Fatal("the second host owns the tables")
	}

	if after := wholeRuleset(t); after != rulesBefore {
		t.Fatalf("the second host changed the tables it does not own:\nbefore:\n%s\nafter:\n%s", rulesBefore, after)
	}

	if after := records(); after != recordsBefore {
		t.Fatalf("the exclusion's records changed:\nbefore:\n%s\nafter:\n%s", recordsBefore, after)
	}

	state, err = LookAtExclusion()
	if err != nil || !state.Held || state.Holder.PID != nodePID || state.Holder.StateDir != nodeEgressStateDir {
		t.Fatalf("after the second host, the exclusion is %+v, %v, want it still the node's", state, err)
	}

	t.Logf("MEASURED after: the ruleset (%d bytes) and the exclusion's records are unchanged, and %s still "+
		"holds it", len(rulesBefore), state.Holder)
}

// billetNodeMainPID is the running billet-node unit's main process, as systemd says.
func billetNodeMainPID(t *testing.T) int {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "systemctl", "show", "billet-node",
		"-p", "MainPID", "--value").Output()
	if err != nil {
		t.Skipf("no billet-node unit to ask: %v", err)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		t.Skipf("billet-node is not running (MainPID %q)", strings.TrimSpace(string(out)))
	}

	return pid
}

// wholeRuleset is the namespace's whole ruleset as nft lists it.
func wholeRuleset(t *testing.T) string {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "nft", "list", "ruleset").Output()
	if err != nil {
		t.Fatalf("nft list ruleset: %v", err)
	}

	return string(out)
}
