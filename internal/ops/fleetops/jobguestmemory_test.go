package fleetops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/guestreport"
)

// memoryStore is a ledger of kept reports, read in lease order after a cursor as the allocator reads them,
// and the peaks written beside them, each once.
type memoryStore struct {
	reports []alloc.PendingGuestMemory
	kept    map[string]alloc.GuestMemory
	writes  int
	failAt  int
}

func (s *memoryStore) GuestReportsWithoutMemory(_ context.Context, after string, limit int,
) ([]alloc.PendingGuestMemory, error) {
	var out []alloc.PendingGuestMemory
	for _, r := range s.reports {
		if _, ok := s.kept[r.LeaseID]; !ok && r.LeaseID > after && len(out) < limit {
			out = append(out, r)
		}
	}

	return out, nil
}

func (s *memoryStore) RecordGuestMemories(_ context.Context, rows []alloc.LeaseGuestMemory) (int, error) {
	s.writes++
	if s.writes == s.failAt {
		return 0, errors.New("the writer slot is held")
	}
	n := 0
	for _, r := range rows {
		if _, ok := s.kept[r.LeaseID]; !ok {
			s.kept[r.LeaseID] = r.Memory
			n++
		}
	}

	return n, nil
}

// encodedReport is a report of batches batches, its peak used of used+available at its middle sample.
func encodedReport(t *testing.T, batches int, used, available int64) []byte {
	t.Helper()

	var bs []guestreport.Batch
	for seq := 1; seq <= batches; seq++ {
		bs = append(bs, guestreport.Batch{Seq: uint64(seq), AgentVersion: "v0.15.0", TicksPerSecond: 100,
			Samples: []guestreport.Sample{{AtMillis: int64(seq) * 1000, MemUsedBytes: 1, MemAvailableBytes: 9}}})
	}
	bs[batches/2].Samples[0].MemUsedBytes, bs[batches/2].Samples[0].MemAvailableBytes = used, available

	r, err := guestreport.Merge(bs)
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	data, err := guestreport.Encode(r)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	return data
}

// THE BACKFILL DERIVES EVERY PEAK BY THE NODE'S RULES, ACROSS PAGES, AND LEAVES A REPORT IT CANNOT READ
// WITHOUT ONE; a run after it finds nothing left.
func TestTheBackfillKeepsEveryReportsPeakByTheNodesRules(t *testing.T) {
	t.Parallel()

	store := &memoryStore{kept: map[string]alloc.GuestMemory{}}
	total := guestMemoryReadPage*2 + 3
	for i := range total {
		p := alloc.PendingGuestMemory{LeaseID: fmt.Sprintf("%032x", i), Codec: alloc.GuestReportCodec,
			Data: encodedReport(t, 3, int64(i), 100), Accepted: 3, FinalSeen: true}
		switch i {
		case 1:
			p.NodeRestarted = true
		case 2:
			p.Data = []byte("no report")
		case 3:
			p.Codec++
		case 4:
			p.Data = nil
		}
		store.reports = append(store.reports, p)
	}

	var out bytes.Buffer
	if err := backfillGuestMemory(t.Context(), store, &out); err != nil {
		t.Fatalf("backfillGuestMemory: %v", err)
	}

	if len(store.kept) != total-3 {
		t.Errorf("kept %d peaks, want every report but the three it cannot read", len(store.kept))
	}
	for _, i := range []int{2, 3, 4} {
		if m, ok := store.kept[fmt.Sprintf("%032x", i)]; ok {
			t.Errorf("report %d, which it cannot read, kept %+v", i, m)
		}
	}
	want := alloc.GuestMemory{KeptWhole: true, Samples: 3, PeakUsedBytes: 50, PeakTotalBytes: 150}
	if got := store.kept[fmt.Sprintf("%032x", 50)]; got != want {
		t.Errorf("report 50 kept %+v, want %+v", got, want)
	}
	if got := store.kept[fmt.Sprintf("%032x", 1)]; got.KeptWhole {
		t.Errorf("a report whose node restarted was kept whole: %+v", got)
	}
	// The first report's middle sample is 0 of 100, so its first, 1 of 10, is its peak.
	if got := store.kept[fmt.Sprintf("%032x", 0)]; got.PeakUsedBytes != 1 || got.PeakTotalBytes != 10 {
		t.Errorf("report 0 kept %+v, want its peak 1 of 10", got)
	}
	if !strings.Contains(out.String(), fmt.Sprintf("read %d guest reports", total)) ||
		!strings.Contains(out.String(), fmt.Sprintf("kept %d", total-3)) ||
		!strings.Contains(out.String(), "3 could not be read") {
		t.Errorf("the backfill said %q", out.String())
	}
	if store.writes != 3 {
		t.Errorf("wrote %d batches, want one a page", store.writes)
	}

	out.Reset()
	if err := backfillGuestMemory(t.Context(), store, &out); err != nil {
		t.Fatalf("backfillGuestMemory (again): %v", err)
	}
	if !strings.Contains(out.String(), "read 3 guest reports") || !strings.Contains(out.String(), "kept 0") {
		t.Errorf("a second run said %q, want only the three it cannot read, read again and kept none", out.String())
	}
}

// A WRITE THAT FAILS STOPS THE BACKFILL AND SAYS HOW FAR IT GOT; a run after it resumes.
func TestABackfillThatFailsSaysHowFarItGotAndResumes(t *testing.T) {
	t.Parallel()

	store := &memoryStore{kept: map[string]alloc.GuestMemory{}, failAt: 2}
	for i := range guestMemoryReadPage * 2 {
		store.reports = append(store.reports, alloc.PendingGuestMemory{LeaseID: fmt.Sprintf("%032x", i),
			Codec: alloc.GuestReportCodec, Data: encodedReport(t, 1, 1, 1), Accepted: 1, FinalSeen: true})
	}

	err := backfillGuestMemory(t.Context(), store, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("after %d reports, %d kept", guestMemoryReadPage*2,
		guestMemoryReadPage)) || !strings.Contains(err.Error(), "the writer slot is held") {
		t.Fatalf("backfillGuestMemory = %v, want the failed write with how far it got", err)
	}

	if err := backfillGuestMemory(t.Context(), store, &bytes.Buffer{}); err != nil {
		t.Fatalf("backfillGuestMemory (resumed): %v", err)
	}
	if len(store.kept) != guestMemoryReadPage*2 {
		t.Errorf("kept %d after the resumed run, want all %d", len(store.kept), guestMemoryReadPage*2)
	}
}
