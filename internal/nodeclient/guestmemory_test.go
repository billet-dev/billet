package nodeclient_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
)

// rawPlane keeps every guest report body as it arrived, before the plane's own decoder reads it.
type rawPlane struct {
	*guestPlane
	mu     sync.Mutex
	bodies [][]byte
}

func (p *rawPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/register" {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}
		p.mu.Lock()
		p.bodies = append(p.bodies, body)
		p.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	p.guestPlane.ServeHTTP(w, r)
}

// A REPORT'S MEMORY PEAK REACHES ONLY A PLANE THAT KNOWS IT (#1043): an older plane's strict decoder would
// refuse the whole report over the key, even as null, and without it the ledger keeps none, which a reader
// reads from the report's head. LITERAL VERSIONS, so moving the constant cannot move the boundary the fleet
// runs.
func TestAMemoryPeakReachesOnlyAPlaneThatKnowsIt(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		version int
		carried bool
	}{{122, false}, {123, true}} {
		plane := &rawPlane{guestPlane: &guestPlane{version: tc.version}}
		c := registeredAt(t, plane)

		report := aGuestReport()
		report.NodeRestarted = false
		peak := alloc.GuestMemory{KeptWhole: true, Samples: 9, PeakUsedBytes: 3, PeakTotalBytes: 4}
		report.Memory = &peak
		if err := c.RecordGuestReport(t.Context(), "l1", 7, report); err != nil {
			t.Fatalf("at wire %d: RecordGuestReport: %v", tc.version, err)
		}

		plane.mu.Lock()
		bodies := plane.bodies
		plane.mu.Unlock()
		if len(bodies) != 1 {
			t.Fatalf("at wire %d the plane was sent %d reports, want one", tc.version, len(bodies))
		}
		var raw struct {
			Report map[string]json.RawMessage `json:"report"`
		}
		if err := json.Unmarshal(bodies[0], &raw); err != nil {
			t.Fatalf("at wire %d the body does not decode: %v", tc.version, err)
		}
		memory, present := raw.Report["memory"]
		if present != tc.carried {
			t.Errorf("at wire %d the body names memory %t (%s), want %t", tc.version, present, memory, tc.carried)
		}
		if tc.carried {
			var got alloc.GuestMemory
			if err := json.Unmarshal(memory, &got); err != nil || got != peak {
				t.Errorf("at wire %d the body's memory is %s (%v), want %+v", tc.version, memory, err, peak)
			}
		}
		if _, ok := raw.Report["accepted"]; !ok {
			t.Errorf("at wire %d the rest of the report did not arrive: %s", tc.version, bodies[0])
		}
		if report.Memory != &peak {
			t.Errorf("at wire %d the caller's report was changed", tc.version)
		}
	}
}
