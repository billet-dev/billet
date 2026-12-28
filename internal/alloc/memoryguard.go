package alloc

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// NodeMemoryGuard is what a node's memory guard holds its purchases to (#754), as
// its registration said, or the zero value for a node that is not guarded.
type NodeMemoryGuard struct {
	// MinAvailable is what the host must keep available after a purchase; zero
	// is "not guarded".
	MinAvailable config.ByteSize
	// MaxFullPressure is the memory `full avg10`, in percent, above which the host
	// buys nothing.
	MaxFullPressure float64
}

// MemoryReading is one report of a guarded host's memory, as the control plane
// received it.
type MemoryReading struct {
	// Available is the kernel's MemAvailable, and FullPressure its memory
	// `full avg10` in percent.
	Available    config.ByteSize
	FullPressure float64
	// Running is the leases whose guests the node launched and had running when it
	// measured, snapshotted before MemAvailable: the open charges a reading is taken to
	// include whole.
	Running map[string]bool
	// Adopted is what each guest the node adopted and proved running held of the host's
	// memory, by lease, the lesser of a read on each side of MemAvailable's: so much of
	// its charge the reading includes. Every other open charge on the host is counted
	// against it.
	Adopted map[string]config.ByteSize
	// At is when the plane received it, on the plane's own clock.
	At time.Time
}

// MemoryReadings is where the allocator asks a guarded host's newest reading. The
// node plane implements it from the reports it receives and keeps none durable: a
// plane that has none (it restarted, or the node has not reported yet) answers
// false, and the host has no memory to sell until it has one.
type MemoryReadings interface {
	MemoryReading(node, incarnation string) (MemoryReading, bool)
}

// How old a guarded host's reading may be: a node reports every MemoryReportEvery.
const (
	MemoryReportEvery   = 5 * time.Second
	memoryReadingStale  = 6 * MemoryReportEvery
	memoryPressureScale = 100
)

// WithMemoryReadings installs where guarded hosts' readings are asked. Without
// it every guarded host has no memory to sell, which is could-not-tell.
func WithMemoryReadings(r MemoryReadings) Option {
	return func(a *Allocator) { a.memory = r }
}

// guardRoom is what one guarded host may still be sold in memory, and what held
// it, in words for a refusal.
type guardRoom struct {
	room config.ByteSize
	why  string
	// net is the reading's MemAvailable less what the host must keep and less what
	// the reading does not include, signed: a reserve deficit stays a deficit. fresh
	// is whether there is such a reading at all.
	net   config.ByteSize
	fresh bool
	// measured is what the host itself says it can still give, its reading's MemAvailable
	// less what it must keep, whatever is charged beside it; zero under its pressure
	// limit, and nothing where read is false.
	measured config.ByteSize
	read     bool
}

// guardRooms is what each guarded host may still be sold in memory, from its newest
// reading: what it had available, less what it must keep, less every open charge on
// it the reading does not include. Zero for a host with no recent reading from its
// current process, or one past its pressure, which is how could-not-tell refuses.
//
// A READING INCLUDES ONLY WHAT THE NODE PROVES IT DOES. The node names the leases
// whose guests it launched and had running when it measured, snapshotted before
// MemAvailable; every other open charge on the host counts against the reading: a
// purchase not launched yet, a launch in progress, compute in custody the node has not
// proved running, anything bought after the snapshot, and every workspace compute, which
// the node does not name, so a guarded host running workspaces is sold less than it could
// be rather than more.
//
// AN ADOPTED GUEST COUNTS FOR WHAT IT HAS NOT TAKEN (#2564): its charge less what the
// node read it to hold, which the reading's MemAvailable is already without, so one that
// has touched nothing counts whole. Counting the charge whole beside a reading that is
// down by it sold nothing on a busy host from a node's restart until its adopted jobs
// ended (2026-12-24: 344 GiB charged, 314.8 held). It is judged per open charge, so what
// a guest held goes with its charge.
//
// WHAT IT DOES NOT CLAIM: a named guest that later touches more of the memory it was
// charged takes from the host after the reading. That is what min_available and the
// pressure guard stand behind (#758: a smaller charge is safe only with the balloon,
// #753, and this guard together).
//
// Read in one statement for the guarded hosts, INSIDE THE CALLER'S TRANSACTION, as
// the rest of the fleet's measurement is.
func (a *Allocator) guardRooms(ctx context.Context, tx querier, guards map[string]nodeGuard,
) (map[string]guardRoom, error) {
	rooms := make(map[string]guardRoom, len(guards))
	if len(guards) == 0 {
		return rooms, nil
	}

	now := a.now()
	readings := make(map[string]MemoryReading, len(guards))
	for host, g := range guards {
		var reading MemoryReading
		ok := false
		if a.memory != nil {
			reading, ok = a.memory.MemoryReading(host, g.incarnation)
		}
		switch age := now.Sub(reading.At); {
		case !ok:
			rooms[host] = guardRoom{why: "no memory reading from its current process"}
		case age > memoryReadingStale:
			rooms[host] = guardRoom{why: fmt.Sprintf("its newest memory reading is %s old", age.Round(time.Second))}
		case reading.FullPressure*memoryPressureScale > float64(g.maxFullCenti):
			rooms[host] = guardRoom{read: true, why: fmt.Sprintf("memory pressure %.2f%% is above its guard's %.2f%%",
				reading.FullPressure, float64(g.maxFullCenti)/memoryPressureScale)}
		default:
			readings[host] = reading
		}
	}
	if len(readings) == 0 {
		return rooms, nil
	}

	rows, err := state.ReadQueries(tx).ListGuardedCharges(ctx)
	if err != nil {
		return nil, fmt.Errorf("alloc: read the open charges on the guarded hosts: %w", err)
	}

	unseen := make(map[string]config.ByteSize, len(readings))
	workspaces := make(map[string]config.ByteSize)
	adopted := make(map[string]adoptedCharges)
	for i := range rows {
		row := &rows[i]
		reading, fresh := readings[row.Host]
		if !fresh || (row.Workspace == 0 && reading.Running[row.ID]) {
			continue
		}

		charge := config.ByteSize(row.Memory)
		if row.Workspace != 0 {
			workspaces[row.Host] += charge
		}
		if held, proved := reading.Adopted[row.ID]; proved && row.Workspace == 0 {
			held = min(max(held, 0), charge)
			sum := adopted[row.Host]
			adopted[row.Host] = adoptedCharges{charged: sum.charged + charge, held: sum.held + held}
			charge -= held
		}
		unseen[row.Host] += charge
	}

	for host, reading := range readings {
		g := guards[host]
		net := reading.Available - g.minAvailable - unseen[host]
		room := max(net, 0)
		why := fmt.Sprintf("%s available, %s kept, %s charged that the reading does not include, %s to sell",
			reading.Available.Approx(), g.minAvailable, unseen[host].Approx(), room.Approx())
		if sum := adopted[host]; sum.charged > 0 {
			why += fmt.Sprintf(" (%s charged to adopted guests, %s of it already in use)",
				sum.charged.Approx(), sum.held.Approx())
		}
		rooms[host] = guardRoom{room: room, net: net, fresh: true, why: why, read: true,
			measured: max(reading.Available-g.minAvailable-workspaces[host], 0)}
	}

	return rooms, nil
}

// adoptedCharges is what a host's adopted guests are charged, and what of it they hold.
type adoptedCharges struct{ charged, held config.ByteSize }

// guardCenti is a pressure in percent as the ledger keeps it, in hundredths, rounded
// DOWN: a limit finer than a hundredth is kept at or below what was written, never
// above it.
func guardCenti(percent float64) int64 {
	return int64(math.Floor(percent * memoryPressureScale))
}

// nodeGuard is a guarded node row's memory guard, and the process its registration
// named, which a reading must come from.
type nodeGuard struct {
	incarnation  string
	minAvailable config.ByteSize
	maxFullCenti int64
}

// guardBounds is what each guarded host could hold in an empty-fleet model once its
// current work ends: its reading's available, less what it must keep, less the
// charges the reading does not include (taken before they are freed), plus what its
// open work is charged, clamped only after the sum so a reserve deficit is not
// forgiven; zero for a host with no fresh, calm reading. Empty when no host is guarded.
// Read once per model, never once per tier.
func (a *Allocator) guardBounds(ctx context.Context, tx querier, guards map[string]nodeGuard,
) (map[string]config.ByteSize, error) {
	if len(guards) == 0 {
		return map[string]config.ByteSize{}, nil
	}

	rooms, err := a.guardRooms(ctx, tx, guards)
	if err != nil {
		return nil, err
	}

	used, _, err := a.usageByNode(ctx, tx)
	if err != nil {
		return nil, err
	}

	bounds := make(map[string]config.ByteSize, len(rooms))
	for host, room := range rooms {
		if !room.fresh {
			bounds[host] = 0

			continue
		}
		bounds[host] = max(room.net+used[host].Memory, 0)
	}

	return bounds, nil
}
