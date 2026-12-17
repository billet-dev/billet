//go:build linux

package egress

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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
// running billet-node's own process with the packaged state directory. Its host's exclusion is a
// probe: it makes no directory or lock file, opens the lock read-only as it is, and lets go of a
// lock it gets at once, before any record is read, so no record, table or sweep follows; a host
// that is not ready never reads or judges the tables; and its nft runner refuses any write while
// it holds no exclusion (#1297). A node starting in the instant a probe holds its lock is refused
// once and takes it at its next recovery; the guard and the quiet host it runs on are what keep
// that from happening. What it proves is the whole stateless ruleset and the exclusion's directory
// byte for byte the same after as before, and the holder still the same billet-node.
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

	// EVERY ENTRY OF THE LOCK DIRECTORY, by name, inode and contents: one made, replaced or
	// written by the second host changes this.
	lockDir := func() string {
		t.Helper()

		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}

		var b strings.Builder

		for _, e := range entries {
			name := filepath.Join(filepath.Dir(path), e.Name())

			info, err := os.Lstat(name)
			if err != nil {
				t.Fatal(err)
			}

			st, _ := info.Sys().(*syscall.Stat_t)
			if st == nil {
				t.Fatalf("%s's stat carries no inode", name)
			}

			raw := []byte(nil)
			if info.Mode().IsRegular() && info.Size() > 0 {
				if raw, err = os.ReadFile(name); err != nil {
					t.Fatal(err)
				}
			}

			fmt.Fprintf(&b, "%s %s inode %d size %d %q\n", e.Name(), info.Mode(), st.Ino, info.Size(), raw)
		}

		return b.String()
	}

	// THE CONFIRMED BRANCH ALONE: the kernel says the node's pid holds the lock, and its record
	// names that pid with the packaged directory. A refusal the kernel could not confirm, or one
	// another pid holds, is worded otherwise and fails this.
	confirmed := fmt.Sprintf(": pid %d with state directory %s, through %s", nodePID, nodeEgressStateDir, path)

	rulesBefore, dirBefore := wholeRuleset(t), lockDir()

	h := NewHost(t.TempDir(), slog.Default())
	h.owner.probe = true

	t.Cleanup(h.Close)

	h.Prepare(t.Context())

	err = h.Ready()
	if !errors.Is(err, ErrExclusionHeld) || !strings.Contains(err.Error(), confirmed) {
		t.Fatalf("the second host's readiness = %v, want the exclusion held by the node (%q)", err, confirmed)
	}

	t.Logf("MEASURED: the second host was refused: %v", err)

	// WITH NO LIST: a recovery of a host that does not own the tables asks again and judges
	// nothing.
	h.Reconcile(t.Context(), nil)

	if err := h.Ready(); !errors.Is(err, ErrExclusionHeld) || !strings.Contains(err.Error(), confirmed) {
		t.Fatalf("after its recovery, the second host's readiness = %v, want the node's still", err)
	}

	if h.Owns() {
		t.Fatal("the second host owns the tables")
	}

	h.Close()

	if after := wholeRuleset(t); after != rulesBefore {
		t.Fatalf("the tables changed while the second host ran (nft list ruleset, stateless):\nbefore:\n%s\n"+
			"after:\n%s", rulesBefore, after)
	}

	if after := lockDir(); after != dirBefore {
		t.Fatalf("the exclusion's directory changed:\nbefore:\n%s\nafter:\n%s", dirBefore, after)
	}

	nodeAfter := billetNodeMainPID(t)

	state, err = LookAtExclusion()
	if nodeAfter != nodePID || err != nil || !state.Held || state.Holder.PID != nodePID ||
		state.Holder.StateDir != nodeEgressStateDir {
		t.Fatalf("after the second host, billet-node is pid %d and the exclusion %+v, %v; want both still pid %d's",
			nodeAfter, state, err, nodePID)
	}

	t.Logf("MEASURED after: the ruleset (%d bytes, stateless) and the exclusion's directory (%d entries) are "+
		"unchanged, and %s still holds it", len(rulesBefore), strings.Count(dirBefore, "\n"), state.Holder)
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

// wholeRuleset is the namespace's whole ruleset as nft lists it, stateless: a counter the
// node's own traffic moves is not a change to its rules.
func wholeRuleset(t *testing.T) string {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "nft", "-s", "list", "ruleset").Output()
	if err != nil {
		t.Fatalf("nft list ruleset: %v", err)
	}

	return string(out)
}
