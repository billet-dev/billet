package host

import (
	"context"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/deployarchive"
	"github.com/billet-dev/billet/internal/pgdump"
)

// postgresClient renders this host's ledger connection for the PostgreSQL
// client programs.
func postgresClient(ctx context.Context, cfg *config.Config) (*pgdump.Client, error) {
	dsn, err := app.LedgerDSN(ctx, cfg)
	if err != nil {
		return nil, err
	}

	return pgdump.New(dsn)
}

// reachesArchiveLedger reports whether a restore or recovery of this archive on
// this host reaches a database: only an archive carrying a PostgreSQL dump, and
// only on a host configured for PostgreSQL. An identity-only archive restores
// without the database's connection string, as it always has, and a mismatched
// host is refused by the planner, which names both sides.
func reachesArchiveLedger(cfg *config.Config, a *deployarchive.Archive) bool {
	return a.Manifest.Ledger.IsDump() && cfg.Server.LedgerBackend() == config.StatePostgres
}

// archiveTargetLedger is the database an archive carrying a PostgreSQL dump is
// put into. forward is a restore or a recovery, which writes through several
// connections; an abandon writes at most one put-back, which pgdump.Restore
// guards itself, and may write nothing at all.
func archiveTargetLedger(ctx context.Context, cfg *config.Config, forward bool) (deployarchive.PostgresLedger, error) {
	client, err := postgresClient(ctx, cfg)
	if err != nil {
		return nil, err
	}

	// ONE SERVER, refused here, before the command seals, fences or copies
	// anything: a restore writes through several connections.
	if forward {
		if err := client.SingleEndpoint(); err != nil {
			return nil, err
		}
	}

	return pgdump.Archive{Client: client}, nil
}
