package state

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"
)

// A MIGRATION BOUNDS ITSELF WHEN ITS CALLER DOES NOT, and names the budget and the
// engine's advice when that bound ends it.
//
// The open path hands migrate a context carrying the startup budget. The
// promotion path hands it the server's, which ends at shutdown and never
// before, and a migration's statements are allowed to wait for their locks,
// so a standby promoting onto a table another session holds would sit inside
// the database for as long as the process lived, saying nothing.
//
// The PostgreSQL half of the wrapping is measured against a real server in
// postgresbackend_test.go. This one drives it through a driver whose BEGIN
// blocks until the context ends, which is what a disk that does not answer looks
// like from here, and checks that the advice is SQLite's own rather than a
// sentence about another session: there is no other session on a file.
func TestAMigrationBoundsItselfWhenItsCallerDoesNot(t *testing.T) {
	blocked := sql.OpenDB(blockingConnector{})

	t.Cleanup(func() { _ = blocked.Close() })

	db := &DB{w: blocked, backend: newSQLiteBackend(t.TempDir())}

	// THE CALLER'S OWN END IS FAR BEHIND THE BUDGET'S AND IS NOT A DEADLINE, as the
	// server's shutdown is not: a migration that bounded nothing ends here cancelled
	// instead of hanging the test.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	giveUp := time.AfterFunc(30*time.Second, cancel)
	defer giveUp.Stop()

	moved, err := db.migrate(ctx, openMode{startupBudget: 50 * time.Millisecond}, "")
	if err == nil {
		t.Fatal("a migration whose BEGIN never returned reported success")
	}

	// NOTHING BEGAN, SO NOTHING MOVED: a report of a move here would send an
	// operator looking for a schema change that never happened.
	if moved != nil {
		t.Errorf("a migration that never began reported %v", moved)
	}

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a migration whose caller has no deadline ended on: %v, want its own budget's deadline", err)
	}

	for _, want := range []string{"the 50ms startup budget", "disk that did not answer"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal should mention %q; got: %v", want, err)
		}
	}

	if strings.Contains(err.Error(), "pg_stat_activity") {
		t.Errorf("a SQLite ledger was given PostgreSQL's advice: %v", err)
	}
}

// blockingConnector hands out connections whose BeginTx waits for the context
// to end and then reports its error, the way a driver stuck on storage does.
type blockingConnector struct{}

func (blockingConnector) Connect(context.Context) (driver.Conn, error) {
	return blockingConn{}, nil
}

func (blockingConnector) Driver() driver.Driver { return blockingDriver{} }

type blockingDriver struct{}

func (blockingDriver) Open(string) (driver.Conn, error) { return nil, errStorageFault }

type blockingConn struct{}

func (blockingConn) Prepare(string) (driver.Stmt, error) { return nil, errStorageFault }
func (blockingConn) Close() error                        { return nil }
func (blockingConn) Begin() (driver.Tx, error)           { return nil, errStorageFault }

func (blockingConn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	<-ctx.Done()

	return nil, ctx.Err()
}
