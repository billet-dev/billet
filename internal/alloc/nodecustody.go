package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// NodeCustodyHash is the custody hash a node process registered with (#2340), the hex SHA-256 of
// its custody secret, and whether the ledger holds one: a process that registered none, or whose
// hash was pruned once no claim could need it, holds none. A read that fails is an error, never
// none.
func (a *Allocator) NodeCustodyHash(ctx context.Context, node, incarnation string) (string, bool, error) {
	var hash string

	err := a.db.View(ctx, func(q querier) error {
		h, err := state.ReadQueries(q).NodeCustodyHash(ctx, ledgerdb.NodeCustodyHashParams{
			Node: node, Incarnation: incarnation,
		})
		if err != nil {
			return err
		}

		hash = h

		return nil
	})

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("alloc: read node %s's custody hash: %w", node, err)
	}

	return hash, true, nil
}
