package state

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgconn"
)

// ErrLedgerSchema is a PostgreSQL connection refused because billet cannot hold it to its ledger's one schema.
var ErrLedgerSchema = errors.New("state: this PostgreSQL connection cannot be held to its ledger's schema")

// ledgerSchema holds every connection of one handle, its writer, its readers and its claim, to one schema (#2401).
//
// THE LEDGER'S SCHEMA IS THE FIRST ON THE OPERATOR'S PATH THAT EXISTS, current_schema(), where its tables are made
// and which its lock's key names. billet names its tables unqualified, so a table missing from that schema would
// resolve to the next one's, and a migration would then alter another deployment's ledger. With the path set to the
// one schema, such a name resolves nowhere, and what named it fails.
type ledgerSchema struct {
	mu    sync.Mutex
	known bool
	name  string
}

// pinSchema sets the path to the ledger's schema alone, and reads back that it is. Asked before the path is
// narrowed: which schema the bookkeeping is found in. An empty path is what a connection with no schema is left with,
// so one made later is not taken up by a connection that never judged it.
const pinSchema = `SELECT coalesce(current_schema(), ''), coalesce((
	SELECT n.nspname FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
	WHERE c.oid = to_regclass('schema_migrations')), '');
SELECT set_config('search_path', coalesce(quote_ident(current_schema()), ''), false);
SELECT coalesce(current_schema(), ''), cardinality(current_schemas(false))`

// pin is a connection's last step before anything uses it, on every one the pools open, one that replaces a lost
// one included. It works the same on a read-only session.
func (s *ledgerSchema) pin(ctx context.Context, conn *pgconn.PgConn) error {
	results, err := conn.Exec(ctx, pinSchema).ReadAll()
	if err != nil {
		return fmt.Errorf("state: hold a connection to the ledger's schema: %w", err)
	}

	if len(results) != 3 || len(results[0].Rows) != 1 || len(results[2].Rows) != 1 {
		return fmt.Errorf("%w: the server's answer was not the one asked for", ErrLedgerSchema)
	}

	schema, bookkeeping := string(results[0].Rows[0][0]), string(results[0].Rows[0][1])

	// A LEDGER FOUND PAST THE FIRST SCHEMA IS NEVER PASSED OVER: held to the first, billet would find it empty and
	// begin a second ledger beside the one it was meant to open.
	if bookkeeping != "" && bookkeeping != schema {
		return fmt.Errorf("%w: its search_path resolves to schema %q, which holds no ledger, and finds one in schema "+
			"%q: name one schema in the data source's search_path", ErrLedgerSchema, schema, bookkeeping)
	}

	schemas := "1"
	if schema == "" {
		schemas = "0"
	}

	if got := results[2].Rows[0]; string(got[0]) != schema || string(got[1]) != schemas {
		return fmt.Errorf("%w: its search_path was set to schema %q alone, and the server answers schema %q of %s",
			ErrLedgerSchema, schema, got[0], got[1])
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// THE HANDLE'S FIRST CONNECTION DECIDES, since the path is read again by each: a schema dropped, or made ahead
	// of the ledger's, under a running control plane would otherwise move its later connections to another ledger.
	if s.known && s.name != schema {
		return fmt.Errorf("%w: it resolves to schema %q, and this ledger was opened in %q", ErrLedgerSchema, schema,
			s.name)
	}

	s.known, s.name = true, strings.Clone(schema)

	return nil
}
