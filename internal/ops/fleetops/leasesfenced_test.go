package fleetops

import (
	"bytes"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
)

// A LEASE FENCED TO A CLAIMANT THAT STOPPED RENEWING IT IS LISTED FOR AN OPERATOR (#2340), naming
// its claimant and what to do, and nothing is said when there is none.
func TestALeaseFencedToAClaimantThatStoppedIsListed(t *testing.T) {
	t.Parallel()

	var none bytes.Buffer
	printFencedUnrenewedTo(&none, nil)

	if none.Len() != 0 {
		t.Errorf("with no fenced lease the section says %q, want nothing", none.String())
	}

	var out bytes.Buffer
	printFencedUnrenewedTo(&out, []alloc.FencedLease{{
		ID: "lease-1", Tier: "linux", Node: "n1", Phase: "quarantine", Holder: "process-second",
		ProvedAt: "2026-12-19T12:00:00Z", LastRenewed: "2026-12-19T12:00:30Z",
	}})

	for _, want := range []string{
		"1 lease(s) a proved custody claim gave to a superseded node process",
		"billet leases release <lease> --force",
		"lease-1", "n1", "quarantine", shortIncarnation("process-second"),
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the section does not say %q:\n%s", want, out.String())
		}
	}
}
