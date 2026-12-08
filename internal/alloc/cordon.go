package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// ErrNodeNotCordonable means a host cannot be cordoned: never registered, or decommissioned.
var ErrNodeNotCordonable = errors.New("alloc: this host cannot be cordoned")

// CordonNode takes one host out of placement for every lease kind, as an operator's
// decision the ledger holds (#1673): through `drained`, which every placement read honours,
// and which every registration of the host keeps set until UncordonNode. A host already
// cordoned keeps its first cordon. It ends nothing running.
func (a *Allocator) CordonNode(ctx context.Context, name, actor string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("alloc: a cordon must name a host")
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		row, err := q.ReadNodeCordon(ctx, name)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: %s is not a host this deployment has ever registered", ErrNodeNotCordonable, name)
		case err != nil:
			return fmt.Errorf("alloc: read node %s: %w", name, err)
		case row.DecommissionedAt != "":
			return fmt.Errorf("%w: %s is decommissioned, so nothing is placed on it already", ErrNodeNotCordonable,
				name)
		}

		if _, err := q.CordonNode(ctx, ledgerdb.CordonNodeParams{
			CordonedAt: a.now().UTC().Format(time.RFC3339Nano), CordonActor: strings.TrimSpace(actor), Name: name,
		}); err != nil {
			return fmt.Errorf("alloc: cordon node %s: %w", name, err)
		}

		return nil
	})
}

// UncordonNode clears an operator's cordon of one host and puts it back into placement,
// unless its pool host's release keeps it out (ADR-030). It answers whether the host was
// cordoned; one never registered is an error.
func (a *Allocator) UncordonNode(ctx context.Context, name string) (bool, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return false, errors.New("alloc: a resume must name a host")
	}

	var cleared bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		cleared = false
		q := state.WriteQueries(tx)

		if _, err := q.ReadNodeCordon(ctx, name); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("alloc: %s is not a host this deployment has ever registered", name)
		} else if err != nil {
			return fmt.Errorf("alloc: read node %s: %w", name, err)
		}

		n, err := q.UncordonNode(ctx, name)
		if err != nil {
			return fmt.Errorf("alloc: resume node %s: %w", name, err)
		}
		cleared = n > 0

		return nil
	})

	return cleared, err
}

// NodeCompute is a workspace compute still charged to a host: a workspace's VMM, a golden's
// build or a browser session, which only an explicit request ends.
type NodeCompute struct {
	ID          string
	Kind        string
	WorkspaceID string
	GoldenID    string
	Phase       string
}

// NodeDrain is what one host still holds, read for `billet drain --node`.
type NodeDrain struct {
	Live        bool
	Cordoned    bool
	CordonedAt  string
	CordonActor string
	// Leases is every lease still outstanding against the host, quarantined and in custody
	// included: what the drain waits on.
	Leases int64
	// Computes is every workspace compute still charged to the host, which the drain names
	// rather than waits on.
	Computes []NodeCompute
}

// Empty reports whether the host is proved to hold nothing: no lease and no workspace
// compute. A host that still holds either, whatever the reason, is never empty.
func (d NodeDrain) Empty() bool { return d.Leases == 0 && len(d.Computes) == 0 }

// NodeDrainState reads what one host holds and whether it is cordoned, in one snapshot.
func (a *Allocator) NodeDrainState(ctx context.Context, name string) (NodeDrain, error) {
	var out NodeDrain

	err := a.db.View(ctx, func(db querier) error {
		q := state.ReadQueries(db)

		row, err := q.ReadNodeCordon(ctx, name)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: %s is not a host this deployment has ever registered", name)
		case err != nil:
			return fmt.Errorf("alloc: read node %s: %w", name, err)
		}

		holdings, err := q.CountNodeHoldings(ctx, name)
		if err != nil {
			return fmt.Errorf("alloc: count what node %s holds: %w", name, err)
		}

		computes, err := q.ListNodeOpenComputes(ctx, name)
		if err != nil {
			return fmt.Errorf("alloc: list the workspace computes on node %s: %w", name, err)
		}

		out = NodeDrain{Live: row.Live == 1, Cordoned: row.CordonedAt != "", CordonedAt: row.CordonedAt,
			CordonActor: row.CordonActor, Leases: holdings.Outstanding - holdings.Workspaces}
		for _, c := range computes {
			out.Computes = append(out.Computes, NodeCompute{ID: c.ID, Kind: c.Kind, WorkspaceID: c.WorkspaceID,
				GoldenID: c.GoldenID, Phase: c.Phase})
		}

		return nil
	})

	return out, err
}

// CordonedNode is one host an operator cordoned, for `billet status`.
type CordonedNode struct {
	Name, CordonedAt, CordonActor string
	Live                          bool
}

// CordonedNodes lists every host an operator cordoned.
func (a *Allocator) CordonedNodes(ctx context.Context) ([]CordonedNode, error) {
	var out []CordonedNode

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListCordonedNodes(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list cordoned nodes: %w", err)
		}
		for _, r := range rows {
			out = append(out, CordonedNode{Name: r.Name, CordonedAt: r.CordonedAt, CordonActor: r.CordonActor,
				Live: r.Live == 1})
		}

		return nil
	})

	return out, err
}
