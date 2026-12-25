package alloc

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// MeasuredRoom is the host that would be given a tier's next lease by what the hosts
// measure. Diagnostic only: nothing is bought by it.
type MeasuredRoom struct {
	// Host has the room, uncharged CPU and memory for the tier's shape and, on a guarded
	// host, that much memory available by its own reading, and is the one placement would
	// choose: another with room is rightly given nothing while this one has it. Empty
	// where none has room.
	Host string
	// Unread is that it has the room by its charges and gave no reading to say so.
	Unread bool
	// Refused is that its own guard refuses what its reading allows, as the guard should
	// where adopted guests have yet to use what they are charged.
	Refused bool
}

// MeasuredRoom reads which host would be given one more of a tier now, taking a guarded
// host's reading as it stands rather than what the guard makes of it, so a guard that
// is itself the fault does not hide the room (#2564, #2611). A limit an operator set (a
// sealed admission, the tier's cap, its target's share, the ceiling, another tier's
// floor) leaves none.
func (a *Allocator) MeasuredRoom(ctx context.Context, tier string) (MeasuredRoom, error) {
	t, ok := a.tiers[tier]
	if !ok {
		return MeasuredRoom{}, fmt.Errorf("%w: %q", ErrUnknownTier, tier)
	}

	var out MeasuredRoom

	err := a.db.View(ctx, func(tx querier) error {
		out = MeasuredRoom{}

		admission, err := state.ReadAdmission(ctx, tx)
		if err != nil {
			return fmt.Errorf("alloc: read admission: %w", err)
		}
		if admission.Sealed() {
			return nil
		}

		if t.MaxConcurrent > 0 {
			open, err := a.countOpenByTier(ctx, tx, t.Label)
			if err != nil {
				return err
			}
			if open >= t.MaxConcurrent {
				return nil
			}
		}

		free, err := a.fleetResources(ctx, tx)
		if err != nil {
			return err
		}

		sold := maps.Clone(free.memory)
		for host, room := range free.guardRooms {
			free.memory[host] = free.uncharged[host]
			if room.read {
				free.memory[host] = min(free.memory[host], room.measured)
			}
		}

		floors, err := a.reserveFloors(ctx, tx, t.Label, free, placementCost{})
		if err != nil {
			return err
		}

		p := free.forTier(a, t)

		host, cost, ok := p.clone().next(t)
		if !ok {
			return nil
		}

		var pots RoomRefusal
		if err := a.whichPotRefuses(ctx, tx, t, p, floors, &pots); err != nil {
			return err
		}

		if !pots.ShareBound && !pots.CeilingBound && !pots.Budgets {
			room, guarded := free.guardRooms[host]
			out = MeasuredRoom{Host: host, Unread: guarded && !room.read,
				Refused: guarded && room.read && sold[host] < cost.memory}
		}

		return nil
	})

	return out, err
}

// HostsAsked reads which hosts hold a job of a tier they have not begun to launch, and how
// many each. A node that takes no command leaves its jobs there until the plane gives up
// on it, and GitHub's count of what waits no longer has them.
func (a *Allocator) HostsAsked(ctx context.Context, tier string) (map[string]int, error) {
	var out map[string]int

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListHostsAskedToLaunch(ctx, tier)
		if err != nil {
			return err
		}

		out = make(map[string]int, len(rows))
		for _, row := range rows {
			out[row.Host] = int(row.Jobs)
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("alloc: read the hosts asked to launch tier %s: %w", tier, err)
	}

	return out, nil
}

// HostsLaunched reads which hosts began a launch of a tier at or after since, for a job
// queued within the day before it.
func (a *Allocator) HostsLaunched(ctx context.Context, tier string, since time.Time) ([]string, error) {
	var hosts []string

	err := a.db.View(ctx, func(tx querier) error {
		var err error
		hosts, err = state.ReadQueries(tx).ListHostsThatLaunched(ctx, ledgerdb.ListHostsThatLaunchedParams{Tier: tier,
			QueuedSince: ts(since.Add(-24 * time.Hour)), Since: ts(since)})

		return err
	})
	if err != nil {
		return nil, fmt.Errorf("alloc: read the hosts that launched tier %s: %w", tier, err)
	}

	return hosts, nil
}
