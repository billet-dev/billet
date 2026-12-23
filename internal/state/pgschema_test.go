package state

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
)

// onSchemas is dsn with its search_path naming schemas, in order.
func onSchemas(t *testing.T, dsn DSN, schemas ...string) DSN {
	t.Helper()

	return DSN(withSearchPath(t, string(dsn), strings.Join(schemas, ",")))
}

// execSQL runs statements on a session of the test's own, which nothing pins.
func execSQL(t *testing.T, dsn DSN, statements ...string) {
	t.Helper()

	conn, err := sql.Open("pgx", string(dsn))
	if err != nil {
		t.Fatalf("open a session: %v", err)
	}

	defer func() { _ = conn.Close() }()

	for _, stmt := range statements {
		if _, err := conn.ExecContext(t.Context(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

// oneValue is a query's one value on a session of the test's own.
func oneValue(t *testing.T, dsn DSN, query string, args ...any) string {
	t.Helper()

	conn, err := sql.Open("pgx", string(dsn))
	if err != nil {
		t.Fatalf("open a session: %v", err)
	}

	defer func() { _ = conn.Close() }()

	var out string
	if err := conn.QueryRowContext(t.Context(), query, args...).Scan(&out); err != nil {
		t.Fatalf("%s: %v", query, err)
	}

	return out
}

// relations counts what a schema holds.
const relations = `SELECT count(*)::text FROM pg_catalog.pg_class c
	JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1`

// migrated opens and closes a ledger, which migrates it.
func migrated(t *testing.T, dsn DSN) {
	t.Helper()

	db, err := OpenPostgres(t.Context(), t.TempDir(), dsn)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// A MIGRATION NEVER ALTERS ANOTHER SCHEMA'S TABLE (#2401): a ledger that lost one of its own, with a second ledger's
// schema behind it on the path, is refused, and the second is left as it was.
func TestAMigrationNeverReachesAnotherSchemasTable(t *testing.T) {
	t.Parallel()

	first, second := requirePostgresSchema(t, "a"), requirePostgresSchema(t, "b")
	a, b := testSchemaName(t.Name()+"a"), testSchemaName(t.Name()+"b")

	migrated(t, first)
	migrated(t, second)

	// Both one migration behind, the one that alters job_history, and the first without that table.
	const behind = `DELETE FROM schema_migrations WHERE version >= 183`

	execSQL(t, second, `ALTER TABLE job_history DROP COLUMN github_started_at`, behind)
	execSQL(t, first, `DROP TABLE job_history CASCADE`, behind)

	db, err := OpenPostgres(t.Context(), t.TempDir(), onSchemas(t, first, a, b))
	if err == nil {
		_ = db.Close()
	}

	if err == nil || !strings.Contains(err.Error(), `relation "job_history" does not exist`) {
		t.Errorf("OpenPostgres: %v, want it refused on the table its own schema lacks", err)
	}

	if got := oneValue(t, second, `SELECT count(*)::text FROM information_schema.columns
		WHERE table_schema = $1 AND table_name = 'job_history' AND column_name = 'github_started_at'`, b); got != "0" {
		t.Error("the migration altered the second schema's table")
	}
}

// A LEDGER PAST THE PATH'S FIRST SCHEMA IS REFUSED, NEVER PASSED OVER for a new one made in the first, by every way in,
// whatever a damaged one lost; and the refusal is not an unreachable database, which a caller would wait out.
func TestALedgerPastTheFirstSchemaIsRefused(t *testing.T) {
	t.Parallel()

	for _, lost := range []string{"", "schema_migrations", "schema_migrations, deployment_binding"} {
		t.Run("lost "+lost, func(t *testing.T) {
			t.Parallel()

			refusedPastTheFirst(t, lost)
		})
	}

	t.Run("the first holds bookkeeping alone", func(t *testing.T) {
		t.Parallel()

		refusedPastTheFirst(t, "", bootstrapSchemaMigrationsPostgres)
	})

	t.Run("the first holds nodes alone", func(t *testing.T) {
		t.Parallel()

		refusedPastTheFirst(t, "", `CREATE TABLE nodes (name text)`)
	})

	t.Run("neither holds one", func(t *testing.T) {
		t.Parallel()

		first := requirePostgresSchema(t, "a")
		requirePostgresSchema(t, "b")

		_, err := PeekPostgresLedger(t.Context(),
			onSchemas(t, first, testSchemaName(t.Name()+"a"), testSchemaName(t.Name()+"b")))
		if !errors.Is(err, ErrLedgerSchema) {
			t.Errorf("a path of two empty schemas: %v, want it refused", err)
		}
	})
}

// refusedPastTheFirst is the case of a second schema's ledger that lost tables, or none, with inFirst run in the first.
func refusedPastTheFirst(t *testing.T, lost string, inFirst ...string) {
	t.Helper()

	empty, ledger := requirePostgresSchema(t, "a"), requirePostgresSchema(t, "b")
	a, b := testSchemaName(t.Name()+"a"), testSchemaName(t.Name()+"b")

	migrated(t, ledger)

	if lost != "" {
		execSQL(t, ledger, `DROP TABLE `+lost)
	}

	execSQL(t, empty, inFirst...)

	held := oneValue(t, empty, relations, a)
	both := onSchemas(t, empty, a, b)

	for name, open := range map[string]func() error{
		"open": func() error {
			db, err := OpenPostgres(t.Context(), t.TempDir(), both)
			if err == nil {
				_ = db.Close()
			}

			return err
		},
		"peek": func() error {
			_, err := PeekPostgresLedger(t.Context(), both)

			return err
		},
		"writer barrier": func() error { return PostgresWriterBarrier(t.Context(), both) },
	} {
		err := open()
		if !errors.Is(err, ErrLedgerSchema) || !strings.Contains(err.Error(), "("+a+", "+b+")") {
			t.Errorf("%s: %v, want it refused naming the path %s, %s", name, err, a, b)
		}

		if Unreachable(err) {
			t.Errorf("%s: the refusal reads as an unreachable database: %v", name, err)
		}
	}

	if got := oneValue(t, empty, relations, a); got != held {
		t.Errorf("the first schema holds %s relations, and held %s", got, held)
	}
}

// EVERY CONNECTION OF A HANDLE NAMES THE LEDGER'S SCHEMA ALONE: its writer, its readers, and the session that holds
// the controller's claim.
func TestEveryLedgerConnectionIsHeldToOneSchema(t *testing.T) {
	t.Parallel()

	dsn := requirePostgresSchema(t, "a")
	requirePostgresSchema(t, "b")
	migrated(t, dsn)

	a, b := testSchemaName(t.Name()+"a"), testSchemaName(t.Name()+"b")

	db, err := OpenPostgres(t.Context(), t.TempDir(), onSchemas(t, dsn, a, b))
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	be, ok := db.backend.(*postgresBackend)
	if !ok || be.claim == nil {
		t.Fatalf("the handle's backend is %T and holds no claim to ask", db.backend)
	}

	for name, pool := range map[string]*sql.DB{"writer": db.w, "reader": db.r, "claim": be.claim} {
		var path string
		if err := pool.QueryRowContext(t.Context(), `SHOW search_path`).Scan(&path); err != nil || path != a {
			t.Errorf("the %s's search_path is %q, %v, want %q", name, path, err, a)
		}
	}
}

// A HANDLE'S LATER CONNECTION THAT RESOLVES ELSEWHERE IS REFUSED: the path is read again by each, and the ledger's
// schema may be gone by then.
func TestALaterConnectionIsHeldToTheFirstOnesSchema(t *testing.T) {
	t.Parallel()

	dsn := requirePostgresSchema(t, "a")
	migrated(t, dsn)
	migrated(t, requirePostgresSchema(t, "b"))

	a, b := testSchemaName(t.Name()+"a"), testSchemaName(t.Name()+"b")

	pools, err := newPostgresBackend(onSchemas(t, dsn, a, b)).dataSources()
	if err != nil {
		t.Fatalf("dataSources: %v", err)
	}

	ping := func(source string) error {
		conn, err := sql.Open("pgx", source)
		if err != nil {
			return err
		}

		defer func() { _ = conn.Close() }()

		return conn.PingContext(t.Context())
	}

	if err := ping(pools.writer); err != nil {
		t.Fatalf("the first connection: %v", err)
	}

	execSQL(t, dsn, `DROP SCHEMA `+a+` CASCADE`)

	if err := ping(pools.reader); !errors.Is(err, ErrLedgerSchema) || !strings.Contains(err.Error(), `opened in "`+a+`"`) {
		t.Errorf("a connection that resolved to the second schema: %v, want it refused", err)
	}
}

// A SCHEMA'S NAME IS QUOTED AS IT IS SET, whatever it holds.
func TestAnyNameOfASchemaIsHeldTo(t *testing.T) {
	t.Parallel()

	dsn := requirePostgres(t)
	odd := testSchemaName(t.Name()) + `, "Odd"`
	quoted := `"` + strings.ReplaceAll(odd, `"`, `""`) + `"`

	execSQL(t, dsn, `DROP SCHEMA IF EXISTS `+quoted, `CREATE SCHEMA `+quoted)

	defer execSQL(t, dsn, `DROP SCHEMA `+quoted)

	if led, err := PeekPostgresLedger(t.Context(), onSchemas(t, dsn, quoted)); err != nil || led.Schema != odd {
		t.Errorf("schema %q, %v, want %q", led.Schema, err, odd)
	}
}

// A CONNECTION THAT FOUND NO SCHEMA TAKES UP NONE MADE LATER, which it never judged.
func TestAConnectionThatFoundNoSchemaTakesUpNone(t *testing.T) {
	t.Parallel()

	dsn := requirePostgres(t)
	late := testSchemaName(t.Name() + "late")

	execSQL(t, dsn, `DROP SCHEMA IF EXISTS `+late)

	pools, err := newPostgresBackend(onSchemas(t, dsn, late)).dataSources()
	if err != nil {
		t.Fatalf("dataSources: %v", err)
	}

	pool, err := sql.Open("pgx", pools.writer)
	if err != nil {
		t.Fatalf("open the pool: %v", err)
	}

	defer func() { _ = pool.Close() }()

	conn, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	defer func() { _ = conn.Close() }()

	execSQL(t, dsn, `CREATE SCHEMA `+late)

	defer execSQL(t, dsn, `DROP SCHEMA `+late)

	var schema string
	if err := conn.QueryRowContext(t.Context(), `SELECT coalesce(current_schema(), '')`).Scan(&schema); err != nil ||
		schema != "" {
		t.Errorf("the connection resolves to schema %q, %v, want none", schema, err)
	}
}
