package state

import "context"

// SealingKeys reads the ledger's registry of sealing keys through an open handle, in
// one read, with each key's count of data keys and the ids data keys name that the
// registry does not register: what `rollout status` reports a controller's key files
// against, on the inspection open it already holds (#1531).
func (db *DB) SealingKeys(ctx context.Context) ([]SealingKeyRecord, []string, error) {
	var (
		out      []SealingKeyRecord
		dangling []string
	)

	err := db.View(ctx, func(q Querier) error {
		var err error

		out, dangling, err = listSealingKeys(ctx, q)

		return err
	})

	return out, dangling, err
}
