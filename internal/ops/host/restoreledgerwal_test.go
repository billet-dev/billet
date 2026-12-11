package host

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// A ROLLBACK RESTORES THE LEDGER WITHOUT THE CANDIDATE'S WRITE-AHEAD LOG (#1557): a
// candidate killed with the ledger open leaves billet.db-wal and -shm beside it, and
// SQLite replays a log onto whatever file has its name. Here the candidate's files are
// taken while its handle is still open, after a write the snapshot does not hold; the
// restore removes the log and the index, and the restored ledger opens as the snapshot
// with nothing of the candidate's in it. Without the removal the open replays the log:
// measured against the real binaries, "database disk image is malformed" (2026-12-05).
func TestARollbackRestoresTheLedgerWithoutTheCandidatesLog(t *testing.T) {
	ctx := t.Context()
	src := ledgertest.Dir(t)
	db, err := state.OpenAdmin(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	if err := db.SnapshotInto(ctx, snapshot); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	ledgertest.StageSuccessor(t, db, "the candidate")

	// THE CANDIDATE KILLED: its files as they are while it still holds the ledger open.
	identity := t.TempDir()
	for _, name := range []string{"billet.db", "billet.db-wal", "billet.db-shm"} {
		body, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			_ = db.Close()
			t.Fatalf("the candidate's %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(identity, name), body, 0o600); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(identity, "billet.db-wal")); err != nil || info.Size() == 0 {
		t.Fatalf("the candidate left no write-ahead log to restore beside (%v); the test stages nothing", err)
	}

	host := &ledgerHost{cfg: &config.Config{Server: &config.ServerConfig{IdentityDir: identity}}}
	if err := host.RestoreLedger(ctx, snapshot); err != nil {
		t.Fatalf("RestoreLedger: %v", err)
	}
	for _, name := range []string{"billet.db-wal", "billet.db-shm"} {
		if _, err := os.Lstat(filepath.Join(identity, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is still beside the restored ledger (%v)", name, err)
		}
	}

	restored, err := state.OpenAdmin(ctx, identity)
	if err != nil {
		t.Fatalf("the restored ledger does not open: %v", err)
	}
	defer func() { _ = restored.Close() }()
	claim, err := restored.ControllerHolder(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if claim.Holder != "" {
		t.Fatalf("the restored ledger holds %q's claim, which the candidate wrote after the snapshot", claim.Holder)
	}
}

// THE LOG GOES BEFORE THE SNAPSHOT IS PUBLISHED: with the publish stopped, the log and
// the index are already gone and the ledger is still the candidate's, so a crash between
// the two leaves a file without its log, which the next attempt replaces, and never the
// snapshot beside one.
func TestTheLogIsGoneBeforeTheSnapshotIsPublished(t *testing.T) {
	identity := t.TempDir()
	ledger := filepath.Join(identity, "billet.db")
	for name, body := range map[string]string{"billet.db": "the candidate's ledger", "billet.db-wal": "its log",
		"billet.db-shm": "its index"} {
		if err := os.WriteFile(filepath.Join(identity, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := restoreLedgerCopy
	t.Cleanup(func() { restoreLedgerCopy = old })
	var sawSidecars []string
	restoreLedgerCopy = func(_, to string, _ os.FileInfo) error {
		for _, name := range []string{"billet.db-wal", "billet.db-shm"} {
			if _, err := os.Lstat(filepath.Join(filepath.Dir(to), name)); !errors.Is(err, fs.ErrNotExist) {
				sawSidecars = append(sawSidecars, name)
			}
		}

		return errors.New("the power went")
	}

	host := &ledgerHost{cfg: &config.Config{Server: &config.ServerConfig{IdentityDir: identity}}}
	if err := host.RestoreLedger(t.Context(), filepath.Join(t.TempDir(), "snapshot.db")); err == nil {
		t.Fatal("a restore whose publish failed succeeded")
	}
	if len(sawSidecars) != 0 {
		t.Fatalf("the snapshot was published beside %v", sawSidecars)
	}
	if body, err := os.ReadFile(ledger); err != nil || string(body) != "the candidate's ledger" {
		t.Fatalf("the ledger is %q, %v; want the candidate's, untouched", body, err)
	}
}

// A LOG THAT CANNOT BE REMOVED STOPS THE RESTORE, and the snapshot is not published beside
// it: what cannot be proved gone may be replayed onto it. The removal's own failure and the
// proof after it both refuse here, defence in depth, so this holds the pair, not either
// alone.
func TestALogThatCannotBeRemovedStopsTheRestore(t *testing.T) {
	identity := t.TempDir()
	ledger := filepath.Join(identity, "billet.db")
	if err := os.WriteFile(ledger, []byte("the candidate's ledger"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A DIRECTORY HOLDING SOMETHING, which a remove by name refuses.
	if err := os.MkdirAll(filepath.Join(ledger+"-wal", "inside"), 0o700); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	if err := os.WriteFile(snapshot, []byte("the snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}

	host := &ledgerHost{cfg: &config.Config{Server: &config.ServerConfig{IdentityDir: identity}}}
	err := host.RestoreLedger(t.Context(), snapshot)
	if err == nil || !strings.Contains(err.Error(), "billet.db-wal") {
		t.Fatalf("a log that could not be removed answered %v", err)
	}
	if body, err := os.ReadFile(ledger); err != nil || !bytes.Equal(body, []byte("the candidate's ledger")) {
		t.Fatalf("the ledger was replaced beside a log still there: %q, %v", body, err)
	}
}
