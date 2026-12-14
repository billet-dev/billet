package app

import (
	"os"
	"strings"
	"testing"
)

// A NODE'S GUEST BRIDGES' WAY OUT IS KEPT AT ITS START, ONCE ITS EGRESS HOST IS READIED AND BEFORE ANY
// GUEST (GHSA-7m25): nodeEgressOptions calls the provider's KeepBridgeExit after the host's Prepare.
func TestANodeKeepsItsGuestBridgesWayOutAtItsStart(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("nodemonitoring.go")
	if err != nil {
		t.Fatal(err)
	}

	body := string(src)

	start := strings.Index(body, "func nodeEgressOptions(")
	if start < 0 {
		t.Fatal("nodeEgressOptions is not in nodemonitoring.go")
	}

	end := strings.Index(body[start:], "\n}\n")
	if end < 0 {
		t.Fatal("nodeEgressOptions does not end")
	}

	fn := body[start : start+end]
	prepared, kept := strings.Index(fn, "host.Prepare(ctx)"), strings.Index(fn, "fc.KeepBridgeExit(ctx)")

	if prepared < 0 || kept < 0 || kept < prepared {
		t.Errorf("nodeEgressOptions does not keep the guest bridges' way out after preparing egress (at %d and %d)",
			prepared, kept)
	}
}
