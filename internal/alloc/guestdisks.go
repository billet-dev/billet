package alloc

import (
	"context"
	"fmt"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// GuestDisksHost is a live Firecracker host placement either refuses an untrusted tier's
// runner for its guest-disks rules, or does not judge (#1761).
type GuestDisksHost struct {
	Node string
	// Judged is whether its registration's wire carries what it found
	// (GuestDisksWireVersion). A host not judged is placed untrusted work as before.
	Judged bool
	// Said is what its newest registration said of its rules, empty where it did not; on a
	// judged host it is never holds.
	Said config.GuestDisks
}

// GuestDisksHosts are the live Firecracker hosts an untrusted tier's runner is not placed on
// for their guest-disks rules, and those below GuestDisksWireVersion, which are not judged,
// in name order (#1761). None when no tier is untrusted and accepts Firecracker, since then
// the rule places nothing either way.
func (a *Allocator) GuestDisksHosts(ctx context.Context) ([]GuestDisksHost, error) {
	untrusted := false
	for label := range a.tiers {
		t := a.tiers[label]
		if t.Trust.Effective() == config.WorkloadUntrusted && t.AcceptsProvider(config.ProviderFirecracker) {
			untrusted = true

			break
		}
	}

	if !untrusted {
		return nil, nil
	}

	var out []GuestDisksHost

	err := a.db.View(ctx, func(q querier) error {
		nodes, err := a.liveNodes(ctx, q)
		if err != nil {
			return err
		}

		out = out[:0]
		for i := range nodes {
			n := &nodes[i]
			switch {
			case n.provider != config.ProviderFirecracker:
			case n.wire < GuestDisksWireVersion:
				out = append(out, GuestDisksHost{Node: n.name})
			case n.guestDisks != config.GuestDisksHolds:
				out = append(out, GuestDisksHost{Node: n.name, Judged: true, Said: n.guestDisks})
			}
		}

		return nil
	})

	return out, err
}

// NodeGuestDisks is what the ledger records of a node's guest-disks rules (#1761): what its
// newest registration said, or what the same process said before it (keepsGuestDisks), empty
// where neither said. The plane holds a launch to it, so after a plane restart a launch is
// held to what placement read, not to a word the node has yet to say again.
func (a *Allocator) NodeGuestDisks(ctx context.Context, name string) (config.GuestDisks, error) {
	var out config.GuestDisks

	err := a.db.View(ctx, func(q querier) error {
		row, err := state.ReadQueries(q).ReadNodeRegistration(ctx, name)
		if err != nil {
			return fmt.Errorf("alloc: read what node %s said of its guest-disks rules: %w", name, err)
		}

		out = guestDisksSaid(config.GuestDisks(row.GuestDisks))

		return nil
	})

	return out, err
}
