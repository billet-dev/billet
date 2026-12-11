package sealingops

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/claimrecord"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/sealing"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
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
	if !errors.Is(err, claimrecord.ErrNotProved) || !strings.Contains(err.Error(), "--not-the-controller") ||
		!strings.Contains(err.Error(), "the ledger says this host holds the claim, at epoch 1") {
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

	// THE FENCE IS THE LEDGER'S EPOCH: a real mint under it is made.
	identity := t.TempDir()
	if _, minted, _, err := app.MintSealingKey(t.Context(), a, identity, fenceDeployment, "operator",
		fence...); err != nil || !minted {
		t.Fatalf("a mint under the proved record's fence: minted %v, %v", minted, err)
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

	// A PROVED STANDBY IS NO CONTROLLER, whatever the flag says.
	standby, err := claimrecord.Self(fenceDeployment, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	standing := t.TempDir()
	if err := claimrecord.Write(standing, standby); err != nil {
		t.Fatal(err)
	}
	for _, override := range []bool{false, true} {
		_, err := claimFence(t.Context(), &out, postgresConfig(), fenceDeployment, a, override, standing)
		if !errors.Is(err, alloc.ErrNotTheController) || !strings.Contains(err.Error(), "is a standby") {
			t.Fatalf("a standby, --not-the-controller %v, answered %v", override, err)
		}
	}

	ledgertest.StageSuccessor(t, admin, "another host")
	for _, override := range []bool{false, true} {
		_, err := claimFence(t.Context(), &out, postgresConfig(), fenceDeployment, a, override, dir)
		if !errors.Is(err, alloc.ErrNotTheController) || !strings.Contains(err.Error(), "another host holds it at epoch 2") {
			t.Fatalf("a claim another host took since, --not-the-controller %v, answered %v", override, err)
		}
	}

	// AND A ROTATION UNDER THE FENCE THE CLAIM HAS MOVED PAST IS REFUSED BY ITS WRITE.
	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: identity}}
	if _, _, _, err := app.RotateSealingKey(t.Context(), a, app.SealingRing(t.Context(), cfg, fenceDeployment, a),
		identity, "operator", fence...); !errors.Is(err, alloc.ErrNotTheController) {
		t.Fatalf("a rotation under a fence the claim moved past answered %v", err)
	}
}

// THE KEY'S WRITE IS HANDED THE FENCE (#1530): with this host's controller proved at the
// ledger's epoch, init and rotate pass the claim to the write, whose transaction reads it
// again; under --not-the-controller they pass none.
func TestAKeyFilesWriteIsHandedTheFence(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("a record is proved from /proc, which only Linux has")
	}
	_, a := claimedLedger(t)
	dir := t.TempDir()
	record, err := claimrecord.Self(fenceDeployment, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := claimrecord.Write(dir, record); err != nil {
		t.Fatal(err)
	}
	oldDir, oldMint, oldRotate := claimRecordDir, mintSealingKey, rotateSealingKey
	t.Cleanup(func() { claimRecordDir, mintSealingKey, rotateSealingKey = oldDir, oldMint, oldRotate })
	var handed []int
	mintSealingKey = func(_ context.Context, _ *alloc.Allocator, _, _, _ string, opts ...alloc.SealingWriteOption) (
		string, bool, []string, error,
	) {
		handed = append(handed, len(opts))

		return "k", true, nil, nil
	}
	rotateSealingKey = func(_ context.Context, _ *alloc.Allocator, _ sealing.Ring, _, _ string,
		opts ...alloc.SealingWriteOption,
	) (string, int, []string, error) {
		handed = append(handed, len(opts))

		return "k", 0, nil, nil
	}
	cfg := postgresConfig()
	cfg.Server.IdentityDir = t.TempDir()
	var out bytes.Buffer
	for _, dir := range []string{dir, t.TempDir()} {
		claimRecordDir = dir
		if _, err := initKeyFile(t.Context(), &out, cfg, fenceDeployment, a, "operator", true); err != nil {
			t.Fatal(err)
		}
		if _, err := rotateKeyFile(t.Context(), &out, cfg, fenceDeployment, a, "operator", true); err != nil {
			t.Fatal(err)
		}
	}
	if len(handed) != 4 || handed[0] != 1 || handed[1] != 1 || handed[2] != 0 || handed[3] != 0 {
		t.Fatalf("the writes were handed %v options; want the fence for the proved controller and none past it", handed)
	}
}

// A KEY ALREADY CURRENT IS ANSWERED, NOT MADE, WHEREVER INIT RUNS: only a key about to be
// made is held to the claim, so init on a host it cannot tell about still says which key
// is current.
func TestInitAnswersACurrentKeyWithoutAProof(t *testing.T) {
	_, a := claimedLedger(t)
	cfg := postgresConfig()
	cfg.Server.IdentityDir = t.TempDir()
	old := claimRecordDir
	claimRecordDir = t.TempDir()
	t.Cleanup(func() { claimRecordDir = old })
	var out bytes.Buffer
	if _, err := initKeyFile(t.Context(), &out, cfg, fenceDeployment, a, "operator", false); err == nil ||
		!errors.Is(err, claimrecord.ErrNotProved) {
		t.Fatalf("a first key with no proof answered %v", err)
	}
	if _, _, _, err := app.MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, fenceDeployment, "operator"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if _, err := initKeyFile(t.Context(), &out, cfg, fenceDeployment, a, "operator", false); err != nil ||
		!strings.Contains(out.String(), "is already") {
		t.Fatalf("a current key with no proof answered %v and said %q", err, out.String())
	}

	// AND THAT ANSWER'S WRITE IS HELD TO NO CLAIM, so a registration it did not foresee is
	// refused by the write itself.
	oldMint := mintSealingKey
	t.Cleanup(func() { mintSealingKey = oldMint })
	var handed []alloc.SealingWriteOption
	mintSealingKey = func(_ context.Context, _ *alloc.Allocator, _, _, _ string, opts ...alloc.SealingWriteOption) (
		string, bool, []string, error,
	) {
		handed = opts

		return "k", false, nil, nil
	}
	if _, err := initKeyFile(t.Context(), &out, cfg, fenceDeployment, a, "operator", false); err != nil {
		t.Fatal(err)
	}
	if len(handed) != 1 {
		t.Fatalf("init over a current key handed %d options, want the fence to no claim", len(handed))
	}
	id, err := sealing.NewID()
	if err != nil {
		t.Fatal(err)
	}
	key, err := sealing.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := a.RegisterSealingKey(t.Context(), id, sealing.Fingerprint(fenceDeployment, id, key), "operator",
		handed...); !errors.Is(err, alloc.ErrNotTheController) {
		t.Fatalf("a registration under that fence answered %v", err)
	}
}
