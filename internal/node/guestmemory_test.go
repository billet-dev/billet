package node

import (
	"net/http"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/guestreport"
)

// THE NODE READS THE REPORT'S MEMORY PEAK FROM THE BYTES THE LEDGER WILL KEEP (#1043), by the readers' rules:
// a complete report kept whole, one whose last batch never came not, and the peak from what it encoded.
func TestTheReportTakenCarriesTheMemoryItsBytesHold(t *testing.T) {
	t.Parallel()

	for _, final := range []bool{true, false} {
		service, clock, token, _ := guestService(t)

		if got := postBatch(t, service, token, "", guestBatch(t, 1, "Build")).Code; got != http.StatusNoContent {
			t.Fatalf("a batch answered %d, want 204", got)
		}
		clock.advance(10 * time.Second)
		query := ""
		if final {
			query = guestFinal
		}
		if got := postBatch(t, service, token, query, guestBatch(t, 2, "Test")).Code; got != http.StatusNoContent {
			t.Fatalf("the second batch answered %d, want 204", got)
		}

		report := takeGuest(t, service, "billet-one")
		want := alloc.GuestMemory{KeptWhole: final, Samples: 2, PeakUsedBytes: 1 << 30, PeakTotalBytes: 4 << 30}
		if report.Memory == nil || *report.Memory != want {
			t.Errorf("final %t: the report carries memory %+v, want %+v", final, report.Memory, want)
		}

		// WHAT A READER OF THE KEPT BYTES WOULD SAY, by the one derivation.
		m, ok := guestreport.DecodeMemory(report.Data, report.Accepted, report.FinalSeen, report.NodeRestarted)
		if !ok || m.KeptWhole != report.Memory.KeptWhole || m.Peak.UsedBytes != report.Memory.PeakUsedBytes {
			t.Errorf("final %t: the bytes say %+v (%t), the report %+v", final, m, ok, report.Memory)
		}
	}
}

// A GUEST THAT NEVER REPORTED HAS NO BYTES, AND SO NO MEMORY: its row carries none, which a reader judges.
func TestAReportWithNoBytesCarriesNoMemory(t *testing.T) {
	t.Parallel()

	service, _, _, _ := guestService(t)
	report := takeGuest(t, service, "billet-one")
	if report.Memory != nil {
		t.Errorf("a report of nothing carries memory %+v", report.Memory)
	}
}
