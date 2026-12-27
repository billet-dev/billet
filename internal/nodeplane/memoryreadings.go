package nodeplane

import (
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// memoryReadings keeps each guarded node's newest memory reading (#754), stamped
// with this plane's clock as it arrived, and nothing durable: a plane that
// restarted has none, and the allocator sells a guarded host nothing until its next
// report. One entry per node, so it is bounded by the fleet. The zero value is
// ready.
type memoryReadings struct {
	mu      sync.Mutex
	entries map[string]memoryEntry
}

type memoryEntry struct {
	incarnation string
	reading     alloc.MemoryReading
}

func (m *memoryReadings) record(node, incarnation string, reading alloc.MemoryReading) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.entries == nil {
		m.entries = make(map[string]memoryEntry)
	}
	m.entries[node] = memoryEntry{incarnation: incarnation, reading: reading}
}

// MemoryReading is the newest reading of node's host, and false when there is
// none, or when the process that sent it is not the incarnation asked about: a
// reading of the host the plane registered before a restart of its node says
// nothing about the registration placement is reading now.
func (p *Plane) MemoryReading(node, incarnation string) (alloc.MemoryReading, bool) {
	p.memory.mu.Lock()
	defer p.memory.mu.Unlock()

	entry, ok := p.memory.entries[node]
	if !ok || entry.incarnation != incarnation {
		return alloc.MemoryReading{}, false
	}

	return entry.reading, true
}

var _ alloc.MemoryReadings = (*Plane)(nil)

// nodeMemory keeps one reading of a guarded node's host memory.
//
// FOR NEW WORK ONLY: a reading decides what a host may still be sold, so a
// superseded process's is refused with the rest of its new work.
func (h *handler) nodeMemory(w http.ResponseWriter, r *http.Request) {
	var req nodeapi.MemoryReportRequest
	if !decode(w, r, &req) {
		return
	}

	if req.AvailableBytes < 0 || math.IsNaN(req.FullPressure) || req.FullPressure < 0 || req.FullPressure > 100 ||
		len(req.RunningLeases) > nodeapi.MaxRunningLeases || len(req.AdoptedMemory) > nodeapi.MaxRunningLeases ||
		slices.ContainsFunc(slices.Collect(maps.Values(req.AdoptedMemory)), func(b int64) bool { return b < 0 }) {
		writeErr(w, http.StatusBadRequest, nodeapi.CodeRefused,
			"a memory reading needs a non-negative MemAvailable, a pressure from 0 to 100, at most "+
				strconv.Itoa(nodeapi.MaxRunningLeases)+" running and as many adopted leases, and no "+
				"adopted guest holding less than nothing")

		return
	}

	running := make(map[string]bool, len(req.RunningLeases))
	for _, lease := range req.RunningLeases {
		running[lease] = true
	}

	adopted := make(map[string]config.ByteSize, len(req.AdoptedMemory))
	for lease, held := range req.AdoptedMemory {
		adopted[lease] = config.ByteSize(held)
	}

	h.plane.memory.record(r.PathValue("node"), r.Header.Get(nodeapi.HeaderIncarnation), alloc.MemoryReading{
		Available: config.ByteSize(req.AvailableBytes), FullPressure: req.FullPressure,
		Running: running, Adopted: adopted, At: time.Now(),
	})

	w.WriteHeader(http.StatusNoContent)
}

// negotiatedMemoryGuard is a registration's memory guard in the allocator's terms,
// and none from a pairing below VersionMemoryGuard, whose node cannot report the
// readings a guard is held to.
func negotiatedMemoryGuard(guard *nodeapi.MemoryGuard, negotiated int) alloc.NodeMemoryGuard {
	if guard == nil || negotiated < nodeapi.VersionMemoryGuard || guard.MinAvailableBytes <= 0 {
		return alloc.NodeMemoryGuard{}
	}

	return alloc.NodeMemoryGuard{
		MinAvailable:    config.ByteSize(guard.MinAvailableBytes),
		MaxFullPressure: guard.MaxFullPressure,
	}
}
