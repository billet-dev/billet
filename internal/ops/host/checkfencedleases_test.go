package host

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
)

// BILLET CHECK WARNS OF A LEASE FENCED TO A CLAIMANT THAT STOPPED RENEWING IT (#2340), naming the
// lease, its node, its claimant, since when, and what an operator does; and says nothing of none.
func TestCheckWarnsOfALeaseFencedToAClaimantThatStopped(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 19, 12, 10, 0, 0, time.UTC)

	var none bytes.Buffer
	writeFencedLeases(&none, nil, now)

	if none.Len() != 0 {
		t.Errorf("with no fenced lease the check says %q, want nothing", none.String())
	}

	var out bytes.Buffer
	writeFencedLeases(&out, []alloc.FencedLease{{
		ID: "lease-1", Node: "n1", Holder: "process-second", ProvedAt: "2026-12-19T12:00:00Z",
		LastRenewed: "2026-12-19T12:05:00Z",
	}}, now)

	for _, want := range []string{
		"WARN lease lease-1 on node n1 is held by process process-second",
		"since 2026-12-19T12:00:00Z", "for 5m0s",
		"billet leases release lease-1 --force",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the check does not say %q:\n%s", want, out.String())
		}
	}
}
