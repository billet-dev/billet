//go:build linux

package egress

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// A RUNNING GUEST WHOSE RULES A FLUSH TOOK AND WHOSE RECORD CANNOT BE READ IS CLOSED ON THE INTERFACE ITS
// INVENTORY NAMES (#1483), on the real kernel, on either kind of interface. Open after the flush, a list's
// guest reaching an address its list never admitted, it reaches nothing once the next process has judged it,
// the kernel's verdicts prove the drop, and once it has gone its rules come off.
func TestRealEgressClosesAGuestItsInventoryNamesWithNoRulesAndNoRecord(t *testing.T) { //nolint:paralleltest // it owns the namespace's firewall.
	if _, ok := enterRealHost(t); !ok {
		return
	}

	for _, kind := range []Kind{BridgePort, Routed} {
		t.Run(string(kind), func(t *testing.T) {
			dropTables(t)

			n := newRealNetwork(t, kind)
			dir := t.TempDir()
			h := realHost(t, dir)
			a := realAttachment(n, kind)

			p, err := Compile([]string{"allowed.test"})
			if err != nil {
				t.Fatal(err)
			}

			if err := h.Attach(t.Context(), a, p); err != nil {
				t.Fatal(err)
			}

			// ITS LIST IN FORCE: the name it allows answers and opens its address, and nothing else is reached.
			n.mustResolve("udp4", "allowed.test.", dnsmessage.RCodeSuccess)
			n.mustConnect(realAllowed, 443)
			n.mustBeRefused(realHardcode, 443)

			h.Close()

			// THE FLUSH, AND A RECORD THAT CANNOT BE READ: open, it reaches what its list never admitted.
			dropTables(t)

			if err := os.WriteFile(filepath.Join(dir, a.Key+recordSuffix), []byte("not json"), 0o600); err != nil {
				t.Fatal(err)
			}

			n.mustConnect(realHardcode, 443)

			next := realHost(t, dir)
			next.ReconcileNamed(t.Context(), map[string]bool{a.Key: true},
				map[string]Running{a.Key: {Interface: a.Interface, Kind: kind}})

			held, err := next.readRules(t.Context())
			if err != nil {
				t.Fatal(err)
			}

			if !held.closes(a.Key, a.Interface, a.Kind) {
				t.Fatal("the kernel's rules do not prove it closed")
			}

			n.mustBeClosed(realAllowed)
			n.mustBeClosed(realHardcode)

			if got := next.Ending(); len(got) != 0 {
				t.Fatalf("Ending() = %v for a guest nothing says had a list", got)
			}

			// IN NO INVENTORY, ITS DEVICE THERE: it stays closed.
			next.ReconcileNamed(t.Context(), map[string]bool{}, nil)
			n.mustBeClosed(realAllowed)
			n.mustBeClosed(realHardcode)

			// GONE: its rules come off, and so does its record.
			sh(t, "ip", "link", "del", a.Interface)
			next.ReconcileNamed(t.Context(), map[string]bool{}, nil)

			out, err := exec.CommandContext(t.Context(), "nft", "list", "ruleset").CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}

			if strings.Contains(string(out), a.Key) {
				t.Fatalf("what is left of it once it has gone:\n%s", out)
			}

			if _, err := os.Stat(filepath.Join(dir, a.Key+recordSuffix)); !os.IsNotExist(err) {
				t.Fatalf("its record stayed once it had gone: %v", err)
			}
		})
	}
}
