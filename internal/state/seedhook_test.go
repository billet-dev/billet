package state_test

import (
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// THE ONE TEMPLATE, ledgertest's, for this package's own tests too: an external test file
// may import it, and its init runs before TestMain.
func init() {
	state.SeedLedgerForTests = ledgertest.Seed
	state.SeedLedgerOneBehindForTests = ledgertest.SeedOneBehind
}
