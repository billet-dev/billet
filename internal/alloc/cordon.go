package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
	"github.com/billet-dev/billet/internal/workspace"
)

// ErrNodeNotCordonable means a host cannot be cordoned: never registered, or decommissioned.
var ErrNodeNotCordonable = errors.New("alloc: this host cannot be cordoned")

// CordonNode takes one host out of placement for every lease kind, as an operator's
// decision the ledger holds (#1673): through `drained`, which every placement read honours,
// and which every registration of the host keeps set until UncordonNode. A host already
// cordoned keeps its first cordon. It ends nothing running.
func (a *Allocator) CordonNode(ctx context.Context, name, actor string) error {
	_, err := a.Cordon(ctx, name, actor)

	return err
}

// Cordon is the cordon the host holds once CordonNode's has been asked.
type Cordon struct {
	Node       string
	CordonedAt string
	Actor      string
	// Already says the host was cordoned before this asked, so the cordon is another's
	// and this one wrote nothing.
	Already bool
}

// Cordon is CordonNode, answering the cordon that stands and whether this call wrote it,
// read in the transaction that writes it, so a caller that lifts only its own cordon
// (`billet resume --node --cordoned-at`) can tell its cordon from one taken before it.
func (a *Allocator) Cordon(ctx context.Context, name, actor string) (Cordon, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Cordon{}, errors.New("alloc: a cordon must name a host")
	}

	var out Cordon

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		out = Cordon{}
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

		at, by := a.now().UTC().Format(time.RFC3339Nano), strings.TrimSpace(actor)

		// THE CORDON THAT STANDS IS THE ONE THE WRITE RETURNS, never the one read before it:
		// a cordon that committed meanwhile is kept by the write, and is not this call's.
		stands, err := q.CordonNode(ctx, ledgerdb.CordonNodeParams{CordonedAt: at, CordonActor: by, Name: name})

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: %s was decommissioned while it was being cordoned", ErrNodeNotCordonable, name)
		case err != nil:
			return fmt.Errorf("alloc: cordon node %s: %w", name, err)
		}

		// ALREADY IF THE READ SAW ONE, OR THE WRITE KEPT ANOTHER: the read alone misses a cordon
		// that committed under it, and the returned row alone misses one with this call's time
		// and actor, which only the same actor within one clock tick could give.
		out = Cordon{Node: name, CordonedAt: stands.CordonedAt, Actor: stands.CordonActor,
			Already: row.CordonedAt != "" || stands.CordonedAt != at || stands.CordonActor != by}

		return nil
	})

	return out, err
}

// UncordonNode clears an operator's cordon of one host and puts it back into placement,
// unless its pool host's release keeps it out (ADR-030). It answers whether the host was
// cordoned; one never registered is an error.
func (a *Allocator) UncordonNode(ctx context.Context, name string) (bool, error) {
	return a.UncordonNodeAt(ctx, name, "")
}

// UncordonNodeAt is UncordonNode for the cordon taken at cordonedAt alone, or any cordon
// when it is empty: a caller lifting the cordon it took (the host role's converge, #1673)
// never lifts one taken before it, or after a resume since. It answers whether it cleared
// a cordon.
func (a *Allocator) UncordonNodeAt(ctx context.Context, name, cordonedAt string) (bool, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return false, errors.New("alloc: a resume must name a host")
	}

	var cleared bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		cleared = false
		q := state.WriteQueries(tx)

		row, err := q.ReadNodeCordon(ctx, name)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("alloc: %s is not a host this deployment has ever registered", name)
		} else if err != nil {
			return fmt.Errorf("alloc: read node %s: %w", name, err)
		}

		// A RESUME OF ANOTHER CORDON lifts nothing, as the uncordon below would answer it.
		if cordonedAt != "" && cordonedAt != row.CordonedAt {
			return nil
		}

		// AN IDLE STOP EC2 WAS ASKED FOR KEEPS ITS CORDON until the stop has landed or its controller
		// has seen it did not (#2256): lifted, the host would take a session its stop then ends.
		if err := idleStopHolds(ctx, q, name, row); err != nil {
			return err
		}

		n, err := q.UncordonNode(ctx, ledgerdb.UncordonNodeParams{Name: name, CordonedAt: cordonedAt})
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

// NodeRelease is a browser session on a host that ran, whose release was asked and whose compute is not yet
// proved gone: it ends by itself, once its save, if it makes one, settled and its VMM stopped (#2557).
type NodeRelease struct {
	Session     string
	Context     string
	RequestedAt time.Time
	// Saves says its profile is still to be saved, or was and its stop is not proved: a session
	// that never makes a save, or lost it, says no.
	Saves bool
	// SaveBy is the bound its save records, zero before it began, and Node its host's contact,
	// from which the bound is read again (browser.SaveBy).
	SaveBy time.Time
	Node   browser.NodeContact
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
	// Releasing is every session among them that ends by itself, which a drain waits for within
	// its save's own bound.
	Releasing []NodeRelease
	// Proved is the host's own proof that it runs nothing, under its cordon: a continuous
	// run of empty answers spanning the absence grace under its current epoch and
	// launch-dispatch generation (RecordCordonClearance). The ledger's word is never it.
	Proved bool
	// WireVersion is the wire the host registered at; below BarrierWireVersion it cannot
	// be asked what it runs, so it is never proved.
	WireVersion int64
	// Suspended is every workspace whose suspension only this host resumes (a generation
	// written, eligible or claimed here, the workspace not ended): nothing runs for it, so
	// it never holds a drain, but a host decommissioned with one strands it, so the drain
	// names it.
	Suspended []string
}

// Drained reports whether the host is drained: the ledger holds nothing on it and the
// host itself proved it runs nothing. Anything else, could-not-tell included, is not.
func (d NodeDrain) Drained() bool { return d.Leases == 0 && len(d.Computes) == 0 && d.Proved }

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

		// THE SUSPENSIONS ONLY THIS HOST RESUMES, as a registration that stopped saying it
		// suspends would strand them.
		suspended, err := q.ListWorkspacesHoldingGenerationsOnNode(ctx,
			ledgerdb.ListWorkspacesHoldingGenerationsOnNodeParams{Node: name, Withdrawn: 1})
		if err != nil {
			return fmt.Errorf("alloc: list the suspended workspaces node %s holds: %w", name, err)
		}

		out = NodeDrain{Live: row.Live == 1, Cordoned: row.CordonedAt != "", CordonedAt: row.CordonedAt,
			CordonActor: row.CordonActor, Leases: holdings.Outstanding - holdings.Workspaces,
			Proved: cordonClearanceProved(&row), WireVersion: row.WireVersion, Suspended: suspended}
		for _, c := range computes {
			out.Computes = append(out.Computes, NodeCompute{ID: c.ID, Kind: c.Kind, WorkspaceID: c.WorkspaceID,
				GoldenID: c.GoldenID, Phase: c.Phase})
		}

		out.Releasing, err = releasingOn(ctx, q, computes)

		return err
	})

	return out, err
}

// releasingOn is the sessions of computes that ran and whose release was asked.
func releasingOn(ctx context.Context, q state.ReadOps, computes []ledgerdb.ListNodeOpenComputesRow,
) ([]NodeRelease, error) {
	held := map[string]bool{}

	for _, c := range computes {
		if workspace.Kind(c.Kind) == workspace.KindBrowserSession {
			held[c.ID] = true
		}
	}

	if len(held) == 0 {
		return nil, nil
	}

	rows, err := q.ListOpenBrowserSessions(ctx)
	if err != nil {
		return nil, fmt.Errorf("alloc: list the browser sessions a host still ends: %w", err)
	}

	var out []NodeRelease

	sessions := sessionsFrom(rows)
	for i := range sessions {
		s := &sessions[i]
		if !held[s.ComputeID] || s.Request != browser.RequestRelease || s.StartedAt.IsZero() {
			continue
		}

		r := NodeRelease{Session: s.ID, Context: s.ContextID, RequestedAt: s.RequestedAt, Saves: s.Persist}

		// A CONTACT THAT CANNOT BE READ IS ONE OUT OF CONTACT, as the save's own controller takes it:
		// a cordon's answer never fails for it.
		if node, err := nodeContactTx(ctx, q, s.ComputeID); err == nil {
			r.Node = node
		}

		version, err := q.ReadBrowserContextVersionOfSession(ctx, s.ID)

		switch {
		case err == nil:
			r.SaveBy = parseStamp(version.SaveBy)
		case !errors.Is(err, sql.ErrNoRows):
			return nil, fmt.Errorf("alloc: read session %s's save: %w", s.ID, err)
		}

		out = append(out, r)
	}

	return out, nil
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
