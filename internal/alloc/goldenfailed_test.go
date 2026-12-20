package alloc

import (
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// failedBuild is a golden whose build ran on wsHost, had its disk read at 8 GiB, and failed; its builder is
// running, at the epoch answered.
func failedBuild(t *testing.T, a *Allocator) (workspace.Golden, workspace.Compute, int64) {
	t.Helper()

	ctx := t.Context()

	g, b, err := a.RequestGoldenBuild(ctx, GoldenBuildRequest{
		Scope: "acme/test", RepositoryID: 7777, Image: wsImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, wsHolder)
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if epoch, err = a.MarkComputeRunning(ctx, b.ID, epoch); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}

	if err := a.RecordGoldenDiskBytes(ctx, g.ID, 8<<30); err != nil {
		t.Fatalf("RecordGoldenDiskBytes: %v", err)
	}

	if err := a.FailGolden(ctx, g.ID, workspace.GoldenBuilding, "test"); err != nil {
		t.Fatalf("FailGolden: %v", err)
	}

	return g, b, epoch
}

// owing is the ids of the failed goldens whose family's reclaim is owed a proof now.
func owing(t *testing.T, a *Allocator) []string {
	t.Helper()

	families, err := a.FailedFamiliesOwingProof(t.Context())
	if err != nil {
		t.Fatalf("FailedFamiliesOwingProof: %v", err)
	}

	var ids []string
	for _, f := range families {
		ids = append(ids, f.ID)
	}

	return ids
}

// A GOLDEN THAT FAILS NOW OWES ITS FAMILY'S RECLAIM A PROOF, AND IS CHARGED ITS READ DISK UNTIL IT IS PROVED
// (#516 stage 4b): while its builder runs, as before, and after its builder is gone, when nothing but the
// proof the golden pass records ends it.
func TestAGoldenFailingNowIsChargedUntilItsFamilysReclaimIsProved(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, _ := newWorkspaceAllocator(t)
	g, b, epoch := failedBuild(t, a)

	listStore(t, a, listingHost(t, a), nil, nil)

	if charged, unknown := goldenCharges(t, a); charged != 8<<30 || unknown != 0 {
		t.Fatalf("a failed build whose builder runs is charged %d (%d unknown), want its 8 GiB", charged, unknown)
	}

	if got := owing(t, a); len(got) != 0 {
		t.Fatalf("a failed build whose builder runs is asked to be reclaimed: %v", got)
	}

	if err := a.MarkComputeGone(ctx, b.ID, epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if charged, _ := goldenCharges(t, a); charged != 8<<30 {
		t.Fatalf("a failed build whose builder is gone is charged %d, want its 8 GiB until its reclaim is proved",
			charged)
	}

	if got := owing(t, a); !slices.Equal(got, []string{g.ID}) {
		t.Fatalf("the failed goldens owing a proof are %v, want %s", got, g.ID)
	}

	if err := a.SettleFailedFamily(ctx, g.ID); err != nil {
		t.Fatalf("SettleFailedFamily: %v", err)
	}

	if charged, unknown := goldenCharges(t, a); charged != 0 || unknown != 0 {
		t.Errorf("once its reclaim is proved the failed build is charged %d (%d unknown), want nothing", charged, unknown)
	}

	if got := owing(t, a); len(got) != 0 {
		t.Errorf("once settled the failed goldens owing a proof are %v, want none", got)
	}
}

// A GOLDEN THAT FAILED BEFORE MIGRATION 177 OWES NOTHING UNTIL A LISTING OF ITS STORE FINDS ITS FAMILY (#516
// stage 4b): a ledger written before this stage left it owing nothing, so an upgrade charges nothing the
// sweep already reclaimed; a family a listing reports still present owes its proof from then on.
func TestAGoldenThatFailedBeforeOwesNothingUntilAListingFindsItsFamily(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, _ := newWorkspaceAllocator(t)

	// TWO FAILED BEFORE THE MIGRATION, their builders long gone: what its DEFAULT leaves every such row.
	var legacy []workspace.Golden

	for range 2 {
		g, b, epoch := failedBuild(t, a)

		if err := a.MarkComputeGone(ctx, b.ID, epoch, workspace.ProofTeardownStopped, ""); err != nil {
			t.Fatalf("MarkComputeGone: %v", err)
		}

		legacy = append(legacy, g)
	}

	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE goldens SET family_owed = 0 WHERE state = 'failed'`)

		return err
	}); err != nil {
		t.Fatalf("write the ledger as one from before migration 177: %v", err)
	}

	epoch := listingHost(t, a)
	listStore(t, a, epoch, nil, nil)

	if charged, unknown := goldenCharges(t, a); charged != 0 || unknown != 0 {
		t.Fatalf("goldens that failed before the migration are charged %d (%d unknown), want nothing", charged, unknown)
	}

	if got := owing(t, a); len(got) != 0 {
		t.Fatalf("goldens that failed before the migration are asked to be reclaimed: %v", got)
	}

	// A LISTING FINDS THE FIRST ONE'S FAMILY STILL THERE, and not the second's, which the sweep took.
	recorded, err := a.RecordStoreListing(ctx, wsHost, wsHolder, epoch, wsStore, time.Now(), nil,
		[]string{legacy[0].BuilderCompute}, nil)
	if err != nil || !recorded {
		t.Fatalf("RecordStoreListing: %t, %v", recorded, err)
	}

	if charged, _ := goldenCharges(t, a); charged != 8<<30 {
		t.Fatalf("a failed golden whose family a listing found is charged %d, want its 8 GiB", charged)
	}

	if got := owing(t, a); !slices.Equal(got, []string{legacy[0].ID}) {
		t.Errorf("the failed goldens owing a proof are %v, want the one a listing found, %s", got, legacy[0].ID)
	}
}

// A FAILED GOLDEN IS NEVER A CHARGE THAT CANNOT BE TOLD (#516 stage 4b): one whose disk was never read is
// charged nothing, refuses nothing and is no golden a listing is held to have missed, since a failed build may
// never have cloned anything.
func TestAFailedGoldenIsNeverAnUnknownCharge(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)
	g := readDisk(t, a, publishedGolden(t, a, epoch))

	unread, b, err := a.RequestGoldenBuild(ctx, GoldenBuildRequest{
		Scope: "acme/other", RepositoryID: 7778, Image: wsImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	if err := a.FailGolden(ctx, unread.ID, workspace.GoldenBuilding, "test"); err != nil {
		t.Fatalf("FailGolden: %v", err)
	}

	if err := a.MarkComputeGone(ctx, b.ID, b.Epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	a.storage = StorageLimits{Deployment: int64(config.TiB)}
	listing := listingHost(t, a)

	if got := unreadOf(t, a); len(got) != 0 {
		t.Fatalf("a listing should read %v, want no failed golden", got)
	}

	recorded, err := a.RecordStoreListing(ctx, wsHost, wsHolder, listing, wsStore, time.Now(), nil,
		[]string{unread.BuilderCompute}, nil)
	if err != nil || !recorded {
		t.Fatalf("RecordStoreListing: %t, %v", recorded, err)
	}

	if charged, unknown := goldenCharges(t, a); charged != 8<<30 || unknown != 0 {
		t.Fatalf("with a failed golden of no read disk the goldens are charged %d (%d unknown), want the "+
			"published one's 8 GiB alone", charged, unknown)
	}

	if _, err := storageCreate(t, a, g, "beside", "octocat", 583231); err != nil {
		t.Errorf("a failed golden of no read disk refused a create: %v", err)
	}
}

// THE FAILED GOLDENS OWING A PROOF ARE ASKED THE LEAST RECENTLY TRIED FIRST (#516 stage 4b): goldens whose
// stores no host answers for, tried and still owed, never hold back one that came after them.
func TestTheFailedGoldensOwingAProofAreAskedTheLeastRecentlyTriedFirst(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, _ := newWorkspaceAllocator(t)

	var ids []string

	for range maxFailedFamilies + 1 {
		g, b, epoch := failedBuild(t, a)

		if err := a.MarkComputeGone(ctx, b.ID, epoch, workspace.ProofTeardownStopped, ""); err != nil {
			t.Fatalf("MarkComputeGone: %v", err)
		}

		ids = append(ids, g.ID)
	}

	first := owing(t, a)
	if len(first) != maxFailedFamilies || slices.Contains(first, ids[maxFailedFamilies]) {
		t.Fatalf("the first ask is %v, want the %d oldest", first, maxFailedFamilies)
	}

	// EACH OF THEM TRIED AND STILL OWED, as ones whose stores no host answers for.
	for _, id := range first {
		if err := a.FailedFamilyTried(ctx, id); err != nil {
			t.Fatalf("FailedFamilyTried: %v", err)
		}
	}

	if next := owing(t, a); len(next) == 0 || next[0] != ids[maxFailedFamilies] {
		t.Errorf("after the oldest were tried the next ask is %v, want %s first", next, ids[maxFailedFamilies])
	}
}

// A GOLDEN THAT FAILED BEFORE MIGRATION 177 IS STILL CHARGED WHILE ITS BUILDER RUNS (#516 stage 4b), as before:
// owing nothing, its read disk is its running builder's, until that builder is proved gone.
func TestAGoldenThatFailedBeforeIsChargedWhileItsBuilderRuns(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, _ := newWorkspaceAllocator(t)
	_, b, epoch := failedBuild(t, a)

	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE goldens SET family_owed = 0 WHERE state = 'failed'`)
		if err != nil {
			return err
		}

		if n, err := res.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("the ledger written as one from before migration 177 changed %d rows (%v), want 1", n, err)
		}

		return nil
	}); err != nil {
		t.Fatalf("write the ledger as one from before migration 177: %v", err)
	}

	listStore(t, a, listingHost(t, a), nil, nil)

	if charged, _ := goldenCharges(t, a); charged != 8<<30 {
		t.Fatalf("a golden that failed before, its builder running, is charged %d, want its 8 GiB", charged)
	}

	if err := a.MarkComputeGone(ctx, b.ID, epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if charged, _ := goldenCharges(t, a); charged != 0 {
		t.Errorf("a golden that failed before, its builder gone and its family never found, is charged %d", charged)
	}
}
