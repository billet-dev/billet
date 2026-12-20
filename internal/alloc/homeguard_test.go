package alloc

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/workspace"
)

const (
	guardIncarnation = "630acf60-1373-4b66-97ea-36306f84bb09"
	guardGeneration  = "0123456789abcdef"
)

// A CEPHFS REMOVAL RECORDS THE GENERATION AND GUARD ITS HOME WAS READ WITH (#2244, migration 175), read back as
// written, and an admission no read of a home answers is refused, nothing recorded: a generation of another shape,
// or a guard on an EFS removal or on a home read absent.
func TestACephFSRemovalRecordsItsHomesGuard(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()
	guard := HomeGuard{Generation: guardGeneration, Guarded: true}

	r, err := a.BeginCephFSHomeRemoval(ctx, 41, 42, testPlace, guardIncarnation, guard, "operator ana")
	if err != nil || r.Guard != guard || r.Target != guardIncarnation {
		t.Fatalf("BeginCephFSHomeRemoval = %+v, %v; want it bound to %s and %+v", r, err, guardIncarnation, guard)
	}

	if got, found, err := a.HomeRemoval(ctx, r.ID); err != nil || !found || got.Guard != guard {
		t.Fatalf("the removal reads back %+v, %v, %v; want its guard %+v", got, found, err, guard)
	}

	for what, admit := range map[string]func() error{
		"a generation of another shape": func() error {
			_, err := a.BeginCephFSHomeRemoval(ctx, 43, 44, testPlace, guardIncarnation,
				HomeGuard{Generation: "0123456789ABCDEF"}, "operator ana")

			return err
		},
		"a guard on a home read absent": func() error {
			_, err := a.BeginCephFSHomeRemoval(ctx, 43, 44, testPlace, "", HomeGuard{Guarded: true}, "operator ana")

			return err
		},
		"an owner's request with a guard on a home read absent": func() error {
			_, err := a.RequestCephFSHomeRemoval(ctx, 43, 44, testPlace, "", HomeGuard{Generation: guardGeneration})

			return err
		},
		"an EFS removal with a guard": func() error {
			_, err := a.beginHomeRemoval(ctx, "", 43, 44, config.HomesEFS, "efs us-west-2 fs-0123456789abcdef0",
				"fsap-0123456789abcdef0", HomeGuard{Guarded: true}, OperatorActor("operator ana"), "")

			return err
		},
	} {
		if err := admit(); !errors.Is(err, ErrHomeRemovalRefused) {
			t.Errorf("%s: %v; want it refused", what, err)
		}
	}

	if _, found, err := a.OpenHomeRemoval(ctx, 43, 44); err != nil || found {
		t.Errorf("a refused admission opened a removal (%v, %v)", found, err)
	}
}

// A RESUME IS HELD TO THE GENERATION ITS REMOVAL WAS ADMITTED AT (#2244): the same incarnation read at another
// generation (given again since, as a restored ledger's removal finds it) is refused, as is a guard the removal was
// not admitted with; a guard admitted and gone now resumes, for its run to judge, and the record keeps the guard it
// was admitted with.
func TestAResumeIsHeldToTheGenerationItsRemovalWasAdmittedAt(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	guarded, err := a.BeginCephFSHomeRemoval(ctx, 41, 42, testPlace, guardIncarnation,
		HomeGuard{Generation: guardGeneration, Guarded: true}, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.ResumeCephFSHomeRemoval(ctx, guarded.ID, 41, 42, testPlace, guardIncarnation,
		HomeGuard{Generation: "fedcba9876543210", Guarded: true}, "operator ana"); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Errorf("a resume at another generation: %v; want it refused", err)
	}

	resumed, err := a.ResumeCephFSHomeRemoval(ctx, guarded.ID, 41, 42, testPlace, guardIncarnation,
		HomeGuard{Generation: guardGeneration}, "operator ana")
	if err != nil || resumed.ID != guarded.ID || resumed.Guard != guarded.Guard {
		t.Errorf("a resume whose guard is gone: %+v, %v; want it resumed, keeping %+v", resumed, err, guarded.Guard)
	}

	unguarded, err := a.BeginCephFSHomeRemoval(ctx, 43, 44, testPlace, guardIncarnation,
		HomeGuard{Generation: guardGeneration}, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.ResumeCephFSHomeRemoval(ctx, unguarded.ID, 43, 44, testPlace, guardIncarnation,
		HomeGuard{Generation: guardGeneration, Guarded: true}, "operator ana"); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Errorf("a resume finding a guard it was not admitted with: %v; want it refused", err)
	}
}

// A RECORD HOLDING A GENERATION OR A GUARD THE LEDGER NEVER WRITES IS DAMAGED (#2244): one of another shape, and
// one on an EFS removal, are each refused to every run.
func TestARecordsGuardIsHeldToWhatTheLedgerWrites(t *testing.T) {
	for what, set := range map[string]string{
		"a generation of another shape": `UPDATE home_removals SET generation = 'NOT-HEX' WHERE id = $1`,
		"a guard on a home read absent": `UPDATE home_removals SET target = '', guarded = 1 WHERE id = $1`,
		"a guard on an EFS removal":     `UPDATE home_removals SET backend = 'efs', target = 'fsap-0123456789abcdef0' WHERE id = $1`,
	} {
		a, _ := newWorkspaceAllocator(t)
		ctx := t.Context()

		r, err := a.BeginCephFSHomeRemoval(ctx, 41, 42, testPlace, guardIncarnation,
			HomeGuard{Generation: guardGeneration, Guarded: true}, "operator ana")
		if err != nil {
			t.Fatal(err)
		}

		if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, set, r.ID)

			return err
		}); err != nil {
			t.Fatal(err)
		}

		got, _, err := a.HomeRemoval(ctx, r.ID)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := got.Window(); !errors.Is(err, ErrHomeRemovalDamaged) {
			t.Errorf("%s: Window = %v; want ErrHomeRemovalDamaged", what, err)
		}
	}
}

// A START OR A RENEWAL MAY CHANGE A HOME ONLY WHILE ITS KEY IS OWED (#2244): the fence a give asks before each change
// it would make of the cluster holds while the compute is charged and its key's record owed, for the owner and entity
// recorded, and refuses once the key is revoked (a successor's move a stale give across a handover finds), at another
// place or entity, and under an open removal.
func TestAGiveIsFencedOnItsKeyStillOwed(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	_, c := runningWorkspace(t, a, g, "fenced")
	ctx := t.Context()

	if err := a.ProveComputeHomeOwed(ctx, c.ID, homePlace, homeEntity, 51, 52); !errors.Is(err,
		ErrComputeHomeNotOwed) {
		t.Fatalf("a key never recorded: %v; want ErrComputeHomeNotOwed", err)
	}

	if err := a.RecordComputeHome(ctx, c.ID, homePlace, homeEntity, 51, 52); err != nil {
		t.Fatalf("RecordComputeHome: %v", err)
	}

	if err := a.ProveComputeHomeOwed(ctx, c.ID, homePlace, homeEntity, 51, 52); err != nil {
		t.Fatalf("a key owed: %v; want the give fenced through", err)
	}

	// A RECORD NOT OWED, whatever its compute's phase (one the ledger never writes beside a charged compute, read as
	// the record says), is no key a give may still make.
	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspace_compute_homes SET state = 'revoked' WHERE compute_id = $1`,
			c.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := a.ProveComputeHomeOwed(ctx, c.ID, homePlace, homeEntity, 51, 52); !errors.Is(err,
		ErrComputeHomeNotOwed) {
		t.Errorf("a record revoked: %v; want ErrComputeHomeNotOwed", err)
	}

	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspace_compute_homes SET state = 'owed' WHERE compute_id = $1`,
			c.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	for what, err := range map[string]error{
		"another place":  a.ProveComputeHomeOwed(ctx, c.ID, "cephfs other homes/billet", homeEntity, 51, 52),
		"another entity": a.ProveComputeHomeOwed(ctx, c.ID, homePlace, homeEntity+"x", 51, 52),
		"another owner":  a.ProveComputeHomeOwed(ctx, c.ID, homePlace, homeEntity, 51, 53),
	} {
		if !errors.Is(err, ErrComputeHomeNotOwed) {
			t.Errorf("%s: %v; want ErrComputeHomeNotOwed", what, err)
		}
	}

	if err := a.MarkComputeGone(ctx, c.ID, c.Epoch, workspace.ProofInventoryAbsent, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if err := a.ProveComputeHomeOwed(ctx, c.ID, homePlace, homeEntity, 51, 52); !errors.Is(err,
		ErrComputeHomeNotOwed) {
		t.Errorf("a compute proved gone: %v; want ErrComputeHomeNotOwed", err)
	}

	if err := a.MarkComputeHomeRevoked(ctx, c.ID, homePlace); err != nil {
		t.Fatalf("MarkComputeHomeRevoked: %v", err)
	}

	if _, err := a.BeginHomeRemoval(ctx, 51, 52, config.HomesCephFS, testPlace, "", "operator"); err != nil {
		t.Fatalf("BeginHomeRemoval: %v", err)
	}

	if err := a.ProveComputeHomeOwed(ctx, c.ID, homePlace, homeEntity, 51, 52); !errors.Is(err, ErrHomeRemovalOpen) {
		t.Errorf("under an open removal: %v; want ErrHomeRemovalOpen", err)
	}
}

// A GIVE'S FENCE IS A WRITE AT THE CONTROLLER'S EPOCH (#2244): a controller whose successor claimed the ledger is
// refused there (ErrLeadershipLost) though the key is still owed, which is what a give stopped across a handover
// finds before its next change of the cluster.
func TestAGivesFenceRefusesAControllerItsSuccessorReplaced(t *testing.T) {
	ctx := t.Context()
	db, admin := openTestLedgerPair(t, true)

	a, err := New(db, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, []config.Tier{tier("small", 2, 4*config.GiB)},
		WithRelease(testRelease))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := db.ClaimController(ctx, "incumbent", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); err != nil {
		t.Fatalf("ClaimController: %v", err)
	}

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces = true

	epoch, err := a.RegisterNode(ctx, reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	g := publishedGolden(t, a, epoch)
	_, c := runningWorkspace(t, a, g, "handed-over")

	if err := a.RecordComputeHome(ctx, c.ID, homePlace, homeEntity, 51, 52); err != nil {
		t.Fatalf("RecordComputeHome: %v", err)
	}

	if err := a.ProveComputeHomeOwed(ctx, c.ID, homePlace, homeEntity, 51, 52); err != nil {
		t.Fatalf("under its own claim: %v; want the give fenced through", err)
	}

	ledgertest.StageSuccessor(t, admin, "successor")

	if err := a.ProveComputeHomeOwed(ctx, c.ID, homePlace, homeEntity, 51, 52); !errors.Is(err,
		state.ErrLeadershipLost) {
		t.Errorf("after its successor claimed the ledger: %v; want ErrLeadershipLost", err)
	}
}
