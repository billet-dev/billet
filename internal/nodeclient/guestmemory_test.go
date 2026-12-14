package nodeclient_test

import (
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
)

// A REPORT'S MEMORY PEAK REACHES ONLY A PLANE THAT KNOWS IT (#1043): an older plane's strict decoder would
// refuse the whole report over the field, and without it the ledger keeps none, which a reader reads from
// the report's head. LITERAL VERSIONS, so moving the constant cannot move the boundary the fleet runs.
func TestAMemoryPeakReachesOnlyAPlaneThatKnowsIt(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		version int
		carried bool
	}{{121, false}, {122, true}} {
		plane := &guestPlane{version: tc.version}
		c := registeredAt(t, plane)

		report := aGuestReport()
		peak := alloc.GuestMemory{KeptWhole: true, Samples: 9, PeakUsedBytes: 3, PeakTotalBytes: 4}
		report.Memory = &peak
		if err := c.RecordGuestReport(t.Context(), "l1", 7, report); err != nil {
			t.Fatalf("at wire %d: RecordGuestReport: %v", tc.version, err)
		}

		plane.mu.Lock()
		if len(plane.got) != 1 {
			plane.mu.Unlock()
			t.Fatalf("at wire %d the plane was sent %d reports, want one", tc.version, len(plane.got))
		}
		sent := plane.got[0].Report
		plane.mu.Unlock()

		if got := sent.Memory != nil && *sent.Memory == peak; got != tc.carried {
			t.Errorf("at wire %d the plane was sent memory %+v, want carried %t", tc.version, sent.Memory,
				tc.carried)
		}
		if sent.Accepted != report.Accepted {
			t.Errorf("at wire %d the rest of the report did not arrive: %+v", tc.version, sent)
		}
		if report.Memory != &peak {
			t.Errorf("at wire %d the caller's report was changed", tc.version)
		}
	}
}
