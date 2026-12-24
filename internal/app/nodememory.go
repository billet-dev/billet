package app

import (
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/hostmem"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/psi"
)

// memorySampleBound is the longest one reading's sampling may take: the running
// leases, MemAvailable and pressure describe one moment, and a sampling held up past
// this is dropped for the next.
const memorySampleBound = time.Second

// NodeMemoryGuard is the node's memory guard as its registration states it (#754),
// or nil for a node that is not guarded.
func NodeMemoryGuard(cfg *config.Config) *nodeapi.MemoryGuard {
	g := cfg.Node.MemoryGuard
	if g == nil {
		return nil
	}

	return &nodeapi.MemoryGuard{
		MinAvailableBytes: int64(g.EffectiveMinAvailable()),
		MaxFullPressure:   g.EffectiveMaxFullPressure(),
	}
}

// readHostMemory is the host's MemAvailable in bytes and its memory `full avg10`
// in percent, and false when either cannot be read: a guarded host that cannot
// tell is sold nothing.
func readHostMemory(meminfo, pressure string) (int64, float64, bool) {
	available, ok := hostmem.Available(meminfo)
	if !ok {
		return 0, 0, false
	}

	full, ok := psi.ReadFull(pressure)
	if !ok {
		return 0, 0, false
	}

	return available, full, true
}

// checkNodeMemoryGuard refuses to start a guarded node whose host cannot report its
// memory: the plane would sell it nothing for as long as it ran.
func checkNodeMemoryGuard(cfg *config.Config, meminfo, pressure string) error {
	if cfg.Node.MemoryGuard == nil {
		return nil
	}
	if _, _, ok := readHostMemory(meminfo, pressure); !ok {
		return fmt.Errorf("node.memory_guard is set, but this host's %s or %s cannot be read, so the "+
			"control plane could never sell it anything; leave the guard unset on this host", meminfo, pressure)
	}

	return nil
}

// NodeMemoryGuardLine is what `billet check` says of a guarded node's host now
// (#754), "" for a node that is not guarded, and the start's refusal for a host
// that cannot read its memory.
func NodeMemoryGuardLine(cfg *config.Config) (string, error) {
	return nodeMemoryGuardLine(cfg, hostmem.MeminfoPath, psi.MemoryPath)
}

func nodeMemoryGuardLine(cfg *config.Config, meminfo, pressure string) (string, error) {
	g := cfg.Node.MemoryGuard
	if g == nil {
		return "", nil
	}
	if err := checkNodeMemoryGuard(cfg, meminfo, pressure); err != nil {
		return "", err
	}

	available, full, _ := readHostMemory(meminfo, pressure)
	sell := max(config.ByteSize(available)-g.EffectiveMinAvailable(), 0)
	verdict := "sells up to " + sell.Approx()
	if full > g.EffectiveMaxFullPressure() {
		verdict = "sells nothing while the pressure is above its guard"
	}

	return fmt.Sprintf("guard    %s available, %s kept, memory pressure %.2f%% (guard %.2f%%): %s",
		config.ByteSize(available).Approx(), g.EffectiveMinAvailable(), full, g.EffectiveMaxFullPressure(),
		verdict), nil
}

// runningSource is what names the leases whose guests this node launched and has
// running, and what the guests it adopted hold; the node runtime's runner is one.
type runningSource interface {
	RunningLeases() []string
	AdoptedMemory() map[string]int64
}

// nodeMemoryReading is one reading of this guarded node's host: the leases whose guests
// it has running, MemAvailable and memory pressure, and what its adopted guests held
// throughout. The guests are read FIRST, so one that starts, or takes memory, before
// MemAvailable is read is counted against the reading rather than taken as included in
// it; and what the adopted hold is read AGAIN AFTER, so memory one gave back in between,
// which MemAvailable then includes, is not taken as held too. A sampling that took longer
// than bound is not sent: a reading must describe one moment.
func nodeMemoryReading(guests runningSource, meminfo, pressure string, bound time.Duration,
) (nodeapi.MemoryReportRequest, bool) {
	start := time.Now()
	running, before := guests.RunningLeases(), guests.AdoptedMemory()

	available, full, ok := readHostMemory(meminfo, pressure)
	if !ok {
		return nodeapi.MemoryReportRequest{}, false
	}

	held := map[string]int64{}
	if len(before) > 0 {
		held = heldThroughout(before, guests.AdoptedMemory())
	}
	if time.Since(start) > bound {
		return nodeapi.MemoryReportRequest{}, false
	}

	return nodeapi.MemoryReportRequest{
		AvailableBytes: available, FullPressure: full, RunningLeases: running, AdoptedMemory: held,
	}, true
}

// heldThroughout is the less of what each guest held at two reads, for those in both.
func heldThroughout(before, after map[string]int64) map[string]int64 {
	held := make(map[string]int64, len(before))
	for lease, bytes := range before {
		if later, ok := after[lease]; ok {
			held[lease] = min(bytes, later)
		}
	}

	return held
}
