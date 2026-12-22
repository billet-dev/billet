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
// THE LEDGER'S SCHEMA IS THE FIRST ON THE OPERATOR'S PATH THAT EXISTS, and the role may use, current_schema(), where
// its tables are made and which its lock's key names. billet names its tables unqualified, so a table missing from that schema would
// resolve to the next one's, and a migration would then alter another deployment's ledger. With the path set to the
// one schema, such a name resolves nowhere, and what named it fails.
type ledgerSchema struct {
	mu    sync.Mutex
	known bool
	name  string
}

// pinSchema sets the path to the ledger's schema alone, and reads back that it is. Asked before the path is
// narrowed: whether either table that says whose a ledger is resolves past that schema, the binding's as well as the
// bookkeeping's, since a damaged ledger may hold one alone. An empty path is what a connection with no schema is left
// with, so one made later is not taken up by a connection that never judged it.
//
// IN A TRANSACTION OF ITS OWN KIND, never the server's default, since a hot standby refuses a SERIALIZABLE one.
const pinSchema = `BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY;
SELECT coalesce(current_schema(), ''), coalesce((
	SELECT min(n.nspname) FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
	WHERE c.oid IN (to_regclass('schema_migrations'), to_regclass('deployment_binding'))
	AND n.nspname <> current_schema()), '');
SELECT set_config('search_path', coalesce(quote_ident(current_schema()), ''), false);
SELECT coalesce(current_schema(), ''), cardinality(current_schemas(false));
COMMIT`

// pin is a connection's last step before anything uses it, on every one the pools open, one that replaces a lost
// one included. It works the same on a read-only session.
func (s *ledgerSchema) pin(ctx context.Context, conn *pgconn.PgConn) error {
	results, err := conn.Exec(ctx, pinSchema).ReadAll()
	if err != nil {
		return fmt.Errorf("state: hold a connection to the ledger's schema: %w", err)
	}

	if len(results) != 5 || len(results[1].Rows) != 1 || len(results[3].Rows) != 1 {
		return fmt.Errorf("%w: the server's answer was not the one asked for", ErrLedgerSchema)
	}

	schema, past := string(results[1].Rows[0][0]), string(results[1].Rows[0][1])

	// A LEDGER FOUND PAST THE FIRST SCHEMA IS NEVER PASSED OVER: held to the first, billet would find it empty and
	// begin a second ledger beside the one it was meant to open.
	if past != "" {
		return fmt.Errorf("%w: its search_path resolves to schema %q, and finds a ledger's tables that schema does not "+
			"hold in schema %q: name the ledger's schema alone in the data source's search_path", ErrLedgerSchema, schema,
			past)
	}

	schemas := "1"
	if schema == "" {
		schemas = "0"
	}

	if got := results[3].Rows[0]; string(got[0]) != schema || string(got[1]) != schemas {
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
