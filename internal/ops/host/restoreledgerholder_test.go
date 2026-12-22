package host

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// ledgerHolderEnv names the state directory TestLedgerHolderProcess opens.
const ledgerHolderEnv = "BILLET_TEST_LEDGER_HOLDER_DIR"

// TestLedgerHolderProcess is not a test. It is an operator command that opened the
// ledger before an upgrade and outlives its rollback: this binary run again, which
// opens it, says so, and writes once its parent says to.
func TestLedgerHolderProcess(t *testing.T) {
	dir := os.Getenv(ledgerHolderEnv)
	if dir == "" {
		t.Skip("not the holder process")
	}

	db, err := state.OpenAdmin(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	// A WRITE FIRST. Measured 2026-12-22: the later write of a handle that had not
	// written yet was in the restored ledger, and of one that had, was lost.
	ledgertest.StageSuccessor(t, db, "the command, before")

	fmt.Println("HOLDS")

	if _, err := os.Stdin.Read(make([]byte, 1)); err != nil {
		return
	}

	switch err := ledgertest.ClaimAs(t.Context(), db, "the command that stayed"); {
	case err == nil:
		fmt.Println("WROTE")
	case errors.Is(err, state.ErrReplaced):
		fmt.Println("REPLACED")
	default:
		t.Fatal(err)
	}
}

// A COMMAND THAT HELD THE LEDGER OPEN THROUGH A ROLLBACK NEVER LOSES A WRITE SILENTLY
// (#2467): the restore publishes the snapshot over the ledger's name, and a handle from
// before it goes on writing to the file that name no longer leads to, so its next write
// is refused.
func TestAWriteFromBeforeARollbackIsRefused(t *testing.T) {
	ctx := t.Context()
	identity := ledgertest.Dir(t)

	helper := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLedgerHolderProcess$", "-test.v",
		"-test.timeout=2m")
	helper.Env = append(os.Environ(), ledgerHolderEnv+"="+identity)
	helper.Stderr = os.Stderr
	stdin, err := helper.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	// OPENED WHILE A CONTROL PLANE RUNS, whose lock it then does without: one that finds
	// the lock free takes it, and the upgrade refuses at its snapshot.
	server, err := state.LockStateDir(identity)
	if err != nil {
		t.Fatal(err)
	}
	held := true
	t.Cleanup(func() {
		if held {
			if err := server.Release(); err != nil {
				t.Errorf("release the lock: %v", err)
			}
		}
	})
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := false
	t.Cleanup(func() {
		if !reaped {
			//nolint:errcheck // the test has failed already; this only reaps what it started.
			_ = helper.Process.Kill()
			//nolint:errcheck // killed above, so its status says nothing.
			_ = helper.Wait()
		}
	})

	said := bufio.NewScanner(stdout)
	var heard []string
	until := func(want string) bool {
		for said.Scan() {
			heard = append(heard, said.Text())
			if strings.Contains(said.Text(), want) {
				return true
			}
		}

		return false
	}
	if !until("HOLDS") {
		t.Fatalf("the holder never opened the ledger: %q", heard)
	}
	if err := server.Release(); err != nil {
		t.Fatal(err)
	}
	held = false

	host := &ledgerHost{cfg: &config.Config{Server: &config.ServerConfig{IdentityDir: identity}}}
	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	if err := host.Fence(ctx, "test"); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if err := host.SnapshotLedger(ctx, snapshot); err != nil {
		t.Fatalf("SnapshotLedger: %v", err)
	}
	if err := host.RestoreLedger(ctx, snapshot); err != nil {
		t.Fatalf("RestoreLedger: %v", err)
	}
	if err := host.ClearFence(ctx, "test"); err != nil {
		t.Fatalf("ClearFence: %v", err)
	}

	// THE RESTORED SERVER RUNS BY NOW, with a write of its own in its log, when the command
	// writes and then closes the file it still holds.
	restored, err := state.OpenAdmin(ctx, identity)
	if err != nil {
		t.Fatalf("the restored ledger does not open: %v", err)
	}
	defer func() { _ = restored.Close() }()
	ledgertest.StageSuccessor(t, restored, "the restored server")
	wal := filepath.Join(identity, "billet.db-wal")
	before, err := os.Stat(wal)
	if err != nil || before.Size() == 0 {
		t.Fatalf("the restored server has no log to lose (%v); the test stages nothing", err)
	}

	if _, err := stdin.Write([]byte("w")); err != nil {
		t.Fatal(err)
	}
	// READ TO ITS END, so the command is never cut off while it still speaks.
	for said.Scan() {
		heard = append(heard, said.Text())
	}
	err = helper.Wait()
	reaped = true
	wrote, refused := slices.Contains(heard, "WROTE"), slices.Contains(heard, "REPLACED")
	if err != nil || wrote == refused {
		t.Fatalf("the command neither wrote nor was refused as replaced (%v): %q", err, heard)
	}

	// SQLITE'S OWN DOING, and pinned here: it leaves the log of a database that moved.
	if after, err := os.Stat(wal); err != nil || !os.SameFile(before, after) {
		t.Errorf("the command's close took the restored server's log (%v)", err)
	}

	reader, err := state.OpenAdmin(ctx, identity)
	if err != nil {
		t.Fatalf("the restored ledger does not open beside its server: %v", err)
	}
	defer func() { _ = reader.Close() }()
	claim, err := reader.ControllerHolder(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if wrote {
		t.Errorf("the command was told its write stood; the restored ledger holds %q", claim.Holder)
	}
	if claim.Holder != "the restored server" {
		t.Errorf("the restored ledger holds %q's claim, want its own server's", claim.Holder)
	}
}
