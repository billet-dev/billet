package sealingops

import (
	"bytes"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/claimrecord"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
)

const fenceDeployment = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// claimedLedger is a ledger whose controller claim this test holds through a
// controller's handle, and an operator's allocator over it, as a key command opens.
func claimedLedger(t *testing.T) (*state.DB, *alloc.Allocator) {
	t.Helper()
	dir := ledgertest.Dir(t)
	controller, err := state.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = controller.Close() })
	if _, err := controller.ClaimController(t.Context(), "this host", fenceDeployment); err != nil {
		t.Fatal(err)
	}
	admin, err := state.OpenAdmin(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	a, err := alloc.New(admin, alloc.Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, nil)
	if err != nil {
		t.Fatal(err)
	}

	return admin, a
}

func postgresConfig() *config.Config {
	return &config.Config{Server: &config.ServerConfig{State: &config.StateConfig{Backend: config.StatePostgres}}}
}

// A KEY FILE IS MADE ONLY WHERE THE CLAIM IS PROVED HELD, ON A SHARED LEDGER (#1530): no
// record of a running controller here is could-not-tell, which refuses unless the
// operator passes --not-the-controller; a SQLite ledger, which has one controller, is
// not asked.
func TestAKeyFileIsMadeOnlyWhereTheClaimIsProvedHeld(t *testing.T) {
	_, a := claimedLedger(t)
	empty := t.TempDir()

	var out bytes.Buffer
	_, err := claimFence(t.Context(), &out, postgresConfig(), fenceDeployment, a, false, empty)
	if !errors.Is(err, claimrecord.ErrNotProved) || !strings.Contains(err.Error(), "--not-the-controller") {
		t.Fatalf("no record answered %v", err)
	}

	fence, err := claimFence(t.Context(), &out, postgresConfig(), fenceDeployment, a, true, empty)
	if err != nil || fence != nil || !strings.Contains(out.String(), "made here anyway (--not-the-controller)") {
		t.Fatalf("no record under --not-the-controller answered %v, %v and said %q", fence, err, out.String())
	}

	sqlite := &config.Config{Server: &config.ServerConfig{}}
	if fence, err := claimFence(t.Context(), &out, sqlite, fenceDeployment, a, false, empty); err != nil || fence != nil {
		t.Fatalf("a SQLite ledger answered %v, %v", fence, err)
	}
}

// A RECORD PROVED BY ITS RUNNING CONTROLLER HOLDS THE KEY TO ITS EPOCH, and a claim
// another host has taken since refuses, --not-the-controller or not; a record of another
// deployment proves nothing.
func TestAProvedRecordHoldsTheKeyToItsEpoch(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("a record is proved from /proc, which only Linux has")
	}
	admin, a := claimedLedger(t)
	dir := t.TempDir()
	record, err := claimrecord.Self(fenceDeployment, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := claimrecord.Write(dir, record); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	fence, err := claimFence(t.Context(), &out, postgresConfig(), fenceDeployment, a, false, dir)
	if err != nil || len(fence) != 1 {
		t.Fatalf("a proved record at the ledger's epoch answered %v, %v", fence, err)
	}

	other, err := claimrecord.Self("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	if err := claimrecord.Write(elsewhere, other); err != nil {
		t.Fatal(err)
	}
	if _, err := claimFence(t.Context(), &out, postgresConfig(), fenceDeployment, a, false,
		elsewhere); !errors.Is(err, claimrecord.ErrNotProved) {
		t.Fatalf("another deployment's record answered %v", err)
	}

	ledgertest.StageSuccessor(t, admin, "another host")
	for _, override := range []bool{false, true} {
		_, err := claimFence(t.Context(), &out, postgresConfig(), fenceDeployment, a, override, dir)
		if !errors.Is(err, alloc.ErrNotTheController) || !strings.Contains(err.Error(), "another host holds it at epoch 2") {
			t.Fatalf("a claim another host took since, --not-the-controller %v, answered %v", override, err)
		}
	}
}
