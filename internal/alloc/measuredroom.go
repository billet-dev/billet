package alloc

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// MeasuredRoom is one host that should be launching a tier's work by what it measures.
// Diagnostic only: nothing is bought by it.
type MeasuredRoom struct {
	Host string
	// Unread is that it has the room by its charges and gave no reading to say so.
	Unread bool
	// Refused is that its own guard refuses what its reading allows, as the guard should
	// where adopted guests have yet to use what they are charged.
	Refused bool
}

// MeasuredRooms reads which hosts should be launching a tier's work now, in the order
// placement reads them: the one it would choose for the tier's next lease, and every one
// it can sell nothing on although the host's own reading, taken as it stands, has the
// room, so a guard that is itself the fault does not hide it (#2564, #2611).
//
// ANOTHER THAT PLACEMENT COULD USE IS NOT NAMED: it is rightly given nothing while the
// first still takes the work. A limit an operator set (a sealed admission, the tier's cap,
// its target's share, the ceiling, another tier's floor) names none.
func (a *Allocator) MeasuredRooms(ctx context.Context, tier string) ([]MeasuredRoom, error) {
	t, ok := a.tiers[tier]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownTier, tier)
	}

	var out []MeasuredRoom

	err := a.db.View(ctx, func(tx querier) error {
		out = nil

		admission, err := state.ReadAdmission(ctx, tx)
		if err != nil {
			return fmt.Errorf("alloc: read admission: %w", err)
		}
		if admission.Sealed() {
			return nil
		}

		// WHAT PLACEMENT WOULD DO, from the arithmetic a purchase uses.
		n, sold, err := a.headroomWithPlacer(ctx, tx, t)
		if err != nil {
			return err
		}

		chosen := ""
		if n > 0 {
			chosen, _, _ = sold.clone().next(t)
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

		share, ceiling, err := a.potRoom(ctx, tx, t, floors)
		if err != nil {
			return err
		}

		p := free.forTier(a, t)
		p.deploymentVCPU = max(min(share.vcpu, ceiling.vcpu), 0)
		p.deploymentMemory = max(min(share.memory, ceiling.memory), 0)

		for _, host := range p.order {
			room, guarded := free.guardRooms[host.name]
			refused := guarded && sold.roomFor(host.name, t) == 0 && p.roomFor(host.name, t) > 0

			if host.name == chosen || refused {
				out = append(out, MeasuredRoom{Host: host.name, Unread: guarded && !room.read,
					Refused: refused && room.read})
			}
		}

		return nil
	})

	return out, err
}

// HostsAsked reads which hosts were given a job of a tier that has not become a runner, and
// how many each: one it holds and has not begun, or one whose launch failed since. A
// node that takes no command leaves its jobs there until the plane gives up on it, and
// GitHub's count of what waits no longer has them.
func (a *Allocator) HostsAsked(ctx context.Context, tier string, failedSince time.Time) (map[string]int, error) {
	var out map[string]int

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListHostsAskedToLaunch(ctx, ledgerdb.ListHostsAskedToLaunchParams{Tier: tier,
			QueuedSince: ts(failedSince.Add(-24 * time.Hour)), FailedSince: ts(failedSince)})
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

// HostsLaunched reads which hosts carried out a launch of a tier they began at or after
// since, for a job queued within the day before it. OPEN IS THE LAUNCHES THAT HAVE NOT COME
// BACK, by lease, which the ledger cannot tell from a runner that waits for its job.
func (a *Allocator) HostsLaunched(ctx context.Context, tier string, since time.Time,
	open map[string]string,
) ([]string, error) {
	var hosts []string

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListLaunchesSince(ctx, ledgerdb.ListLaunchesSinceParams{Tier: tier,
			QueuedSince: ts(since.Add(-24 * time.Hour)), Since: ts(since)})
		if err != nil {
			return err
		}

		hosts = nil
		for _, row := range rows {
			if _, hangs := open[row.LeaseID]; !hangs && !slices.Contains(hosts, row.Host) {
				hosts = append(hosts, row.Host)
			}
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("alloc: read the hosts that launched tier %s: %w", tier, err)
	}

	return hosts, nil
}
