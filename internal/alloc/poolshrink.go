package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// ErrPoolHostNotIdle is a pool host the scaler proposed for release that, read again in
// the release's own transaction, holds something, has a release asked for already, or
// was not idle long enough. Nothing was written.
var ErrPoolHostNotIdle = errors.New("alloc: the pool host is not idle")

// ErrPoolAtFloor is an automatic release that would leave its architecture fewer ready
// serving hosts than its floor, counted in the release's own transaction: a person's release
// committed since the scaler read the pool counts. Nothing was written.
var ErrPoolAtFloor = errors.New("alloc: the pool is at its floor")

// PoolIdleHost is a joined pool host that holds nothing, with when it last held
// something: the end of its newest job, or its node's admission if it never ran one.
type PoolIdleHost struct {
	Order string
	Node  string
	Arch  config.Arch
	Since time.Time
	// Joined is its node's admission, zero when it cannot be read.
	Joined time.Time
	// Images are the guest images its node's newest registration said it can boot,
	// ImagesKnown that it said, and Wire the wire it registered at, zero for a node not
	// registered yet (#1544).
	Images      []string
	ImagesKnown bool
	Wire        int
	// Live is whether its node is live, which a control plane's start clears until it
	// registers again, as does its plane giving up on it or its withdrawing; and Drained
	// whether it takes no work.
	Live    bool
	Drained bool
}

// PoolIdleHosts lists the joined pool hosts that hold nothing. A host whose idleness
// cannot be read (no admission recorded, a time this binary cannot parse) is left out:
// could-not-tell is never idle.
func (a *Allocator) PoolIdleHosts(ctx context.Context) ([]PoolIdleHost, error) {
	var out []PoolIdleHost

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListPoolIdleHosts(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the idle pool hosts: %w", err)
		}

		out = out[:0]

		for i := range rows {
			r := &rows[i]
			since, ok := idleSince(r.LastFinished, r.Joined)
			if !ok {
				continue
			}

			joined, _ := idleSince("", r.Joined)
			h := PoolIdleHost{
				Order: r.OrderID, Node: r.NodeName, Arch: config.Arch(r.Arch), Since: since, Joined: joined,
				ImagesKnown: r.GuestImagesKnown == 1, Wire: int(r.WireVersion), Live: r.Live == 1,
				Drained: r.Drained == 1,
			}
			if r.GuestImages != "" {
				h.Images = strings.Split(r.GuestImages, ",")
			}
			out = append(out, h)
		}

		return nil
	})

	return out, err
}

// PoolShrinkReason begins the reason of every release the pool's own shrink asks for,
// and no person's: RequestPoolRelease refuses a reason that begins with it, so a release
// carrying it was the pool's.
const PoolShrinkReason = "idle since "

// PoolReady is which serving pool hosts serve their architecture's `@verified` work (#1544):
// Images, by architecture, are the images that work boots, and a host admitted after
// ImportedBy, at GuestImagesWireVersion, that has not said it holds every one of its
// architecture's is still importing, and serves none of that work, idle or busy. The zero
// value counts every serving host, as before.
type PoolReady struct {
	Images     map[config.Arch][]string
	ImportedBy time.Time
}

// Importing reports whether a host of arch, whose node said images (known that it said) at
// wire, admitted at joined, is still importing by r. An admission that cannot be read (zero)
// is could-not-tell, and so within the window: a host lacking an image is no ready host on
// it.
func (r PoolReady) Importing(arch config.Arch, wire int, images []string, known bool, joined time.Time) bool {
	need := r.Images[arch]
	if len(need) == 0 || wire < GuestImagesWireVersion || !joined.IsZero() && !joined.After(r.ImportedBy) {
		return false
	}

	return slices.ContainsFunc(need, func(name string) bool { return !known || !slices.Contains(images, name) })
}

// ReleaseIdlePoolHost asks for the release of a joined pool host on the pool's word, in
// one transaction that reads it again: it must still hold nothing, have no release asked
// for, and have held nothing since idleBefore, or it answers ErrPoolHostNotIdle; and its
// architecture must keep at least floor serving hosts without it, counted ready by ready
// (one still importing serves none of the work its image boots), or it answers
// ErrPoolAtFloor. Either way nothing is written. The release then proves itself as any
// other does (ADR-030): a timer proposes a drain; only the proof releases.
func (a *Allocator) ReleaseIdlePoolHost(
	ctx context.Context, order string, idleBefore time.Time, floor int, reason string, ready PoolReady,
) error {
	if reason == "" {
		return fmt.Errorf("alloc: releasing idle pool order %s needs a reason", order)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		row, err := q.ReadPoolIdleHost(ctx, order)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: pool order %s holds something, is not placed and joined, or its release "+
				"was asked for", ErrPoolHostNotIdle, order)
		case err != nil:
			return fmt.Errorf("alloc: read whether pool order %s is idle: %w", order, err)
		}

		since, ok := idleSince(row.LastFinished, row.Joined)
		if !ok || since.After(idleBefore) {
			return fmt.Errorf("%w: pool order %s has not been idle since %s", ErrPoolHostNotIdle, order,
				idleBefore.UTC().Format(time.RFC3339))
		}

		serving, counted, err := servingHosts(ctx, q, ready)
		if err != nil {
			return err
		}
		// A HOST THAT SERVES NOTHING (its node never registered, or is drained, or is not
		// live, or it is still importing) leaves the floor as it was by its release.
		left := serving[config.Arch(row.Arch)]
		if counted[row.NodeName] {
			left--
		}
		if left < floor {
			return fmt.Errorf("%w: releasing pool order %s would leave %s %d ready host(s), below its floor of %d",
				ErrPoolAtFloor, order, row.Arch, left, floor)
		}

		return requestJoinedReleaseTx(ctx, q, order, row.NodeName, reason, a.now().UTC())
	})
}

// PoolServingHosts counts each architecture's pool hosts that can take work: placed, no
// release asked for, and a node joined from it that placement would use now, live and
// not drained, and not still importing by ready. A host whose node was admitted but never
// registered is not one, though its order names the node, and nor is one drained or
// decommissioned.
func (a *Allocator) PoolServingHosts(ctx context.Context, ready PoolReady) (map[config.Arch]int, error) {
	var out map[config.Arch]int

	err := a.db.View(ctx, func(q querier) error {
		var err error
		out, _, err = servingHosts(ctx, state.ReadQueries(q), ready)

		return err
	})

	return out, err
}

// servingHosts counts each architecture's serving pool hosts that ready says are not still
// importing, and names them by node.
func servingHosts(ctx context.Context, q state.ReadOps, ready PoolReady) (map[config.Arch]int, map[string]bool, error) {
	rows, err := q.ListPoolServingHosts(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("alloc: count the serving pool hosts: %w", err)
	}

	out := make(map[config.Arch]int, len(rows))
	counted := make(map[string]bool, len(rows))
	for i := range rows {
		r := &rows[i]
		var images []string
		if r.GuestImages != "" {
			images = strings.Split(r.GuestImages, ",")
		}
		joined, _ := idleSince("", r.Joined)
		if ready.Importing(config.Arch(r.Arch), int(r.WireVersion), images, r.GuestImagesKnown == 1, joined) {
			continue
		}
		out[config.Arch(r.Arch)]++
		counted[r.NodeName] = true
	}

	return out, counted, nil
}

// idleSince is the later of a host's newest job's end and its node's admission, and
// whether either could be read. A value this binary cannot parse makes the answer
// unknown rather than older: an unreadable time is never read as idle.
func idleSince(lastFinished, joined string) (time.Time, bool) {
	var since time.Time

	for _, s := range []string{lastFinished, joined} {
		if s == "" {
			continue
		}

		t, err := time.Parse(timestampFormat, s)
		if err != nil {
			return time.Time{}, false
		}

		if t.After(since) {
			since = t
		}
	}

	return since, !since.IsZero()
}
