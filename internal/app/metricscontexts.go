package app

import (
	"context"
	"fmt"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/metrics"
)

// familyContextObjectsFailing is how many browser contexts' objects the sweep last failed to
// delete (#1186).
const familyContextObjectsFailing = "billet_browser_context_objects_failing"

var contextObjectsFailingFamily = metrics.Family{Name: familyContextObjectsFailing,
	Help: "Objects of browser contexts' versions the controller's sweep last failed to delete from the " +
		"store server.browsers.contexts names, and has not yet proved gone (#1186): each is kept longer than " +
		"needed, never lost or exposed, and asked again once the sweep has nothing else waiting. The log says " +
		"why each failed. Absent where no store is named."}

// contextObjectsLedger is what the gauge reads: the allocator, or a test's.
type contextObjectsLedger interface {
	ContextBlobsFailing(ctx context.Context, store string) (int, error)
}

// withContextObjects has a source also serve how many contexts' objects the sweep cannot
// remove, where the deployment keeps contexts: read in the same scrape, through the reader
// pool, and a read that fails fails the source rather than report none failing.
func withContextObjects(source MetricsSource, ledger contextObjectsLedger, cfg *config.Config) MetricsSource {
	if !contextsKept(cfg) {
		return source
	}

	store := contextStoreIdentity(cfg.Server.Browsers.Contexts)
	read := source.read
	source.families = append(append([]metrics.Family(nil), source.families...), contextObjectsFailingFamily)

	source.read = func(ctx context.Context) (metrics.Snapshot, error) {
		snap, err := read(ctx)
		if err != nil {
			return nil, err
		}

		n, err := ledger.ContextBlobsFailing(ctx, store)
		if err != nil {
			return nil, fmt.Errorf("browser context objects failing: %w", err)
		}

		snap[familyContextObjectsFailing] = []metrics.Sample{{Value: float64(n)}}

		return snap, nil
	}

	return source
}
