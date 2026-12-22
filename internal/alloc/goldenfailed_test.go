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

// owing is the ids of wsStore's failed goldens whose family is owed a proof that it is gone, as the reclaim pass
// reads them before it asks for a listing.
func owing(t *testing.T, a *Allocator) []string {
	t.Helper()

	families, err := a.FailedFamiliesOwingProof(t.Context(), wsStore)
	if err != nil {
		t.Fatalf("FailedFamiliesOwingProof: %v", err)
	}

	var ids []string
	for _, f := range families {
		ids = append(ids, f.ID)
	}

	return ids
}

// settle records wsHost's registration epoch listing wsStore holding listed, judged against the failed goldens
// owing their proof read before it, and fails t unless it was recorded.
func settle(t *testing.T, a *Allocator, epoch int64, listed []string) {
	t.Helper()

	owed, err := a.FailedFamiliesOwingProof(t.Context(), wsStore)
	if err != nil {
		t.Fatalf("FailedFamiliesOwingProof: %v", err)
	}

	recorded, err := a.RecordStoreListing(t.Context(), wsHost, wsHolder, epoch, wsStore, time.Now(), nil, owed, listed,
		nil)
	if err != nil || !recorded {
		t.Fatalf("RecordStoreListing: %t, %v", recorded, err)
	}
}

// legacy writes every failed golden as migration 178 leaves one that failed before it: owing nothing.
func legacy(t *testing.T, a *Allocator, want int64) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		res, err := tx.ExecContext(t.Context(), `UPDATE goldens SET family_owed = 0 WHERE state = 'failed'`)
		if err != nil {
			return err
		}

		if n, err := res.RowsAffected(); err != nil || n != want {
			t.Fatalf("writing the ledger as one from before migration 178 changed %d rows (%v), want %d", n, err, want)
		}

		return nil
	}); err != nil {
		t.Fatalf("write the ledger as one from before migration 178: %v", err)
	}
}

// A GOLDEN THAT FAILS NOW IS CHARGED ITS READ DISK UNTIL A LISTING PROVES ITS FAMILY GONE (#516 stage 4b): while
// its builder runs, as before, and after its builder is gone, while every recorded listing of its store holds
// its family; the first that does not, asked after its builder was proved gone, ends it.
func TestAGoldenFailingNowIsChargedUntilAListingProvesItsFamilyGone(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, _ := newWorkspaceAllocator(t)
	g, b, epoch := failedBuild(t, a)
	listing := listingHost(t, a)

	listStore(t, a, listing, nil, nil)

	if charged, unknown := goldenCharges(t, a); charged != 8<<30 || unknown != 0 {
		t.Fatalf("a failed build whose builder runs is charged %d (%d unknown), want its 8 GiB", charged, unknown)
	}

	// ITS BUILDER RUNS: no listing may judge it, since its builder could still make its family.
	if got := owing(t, a); len(got) != 0 {
		t.Fatalf("a failed build whose builder runs is judged by a listing: %v", got)
	}

	if err := a.MarkComputeGone(ctx, b.ID, epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if got := owing(t, a); !slices.Equal(got, []string{g.ID}) {
		t.Fatalf("the failed goldens a listing would judge are %v, want %s", got, g.ID)
	}

	// A LISTING THAT HOLDS ITS FAMILY ENDS NOTHING.
	settle(t, a, listing, []string{g.BuilderCompute})

	if charged, _ := goldenCharges(t, a); charged != 8<<30 {
		t.Fatalf("a failed build whose family a listing holds is charged %d, want its 8 GiB", charged)
	}

	// NOR ONE NOT RECORDED: of another registration, or of another store.
	owed, err := a.FailedFamiliesOwingProof(ctx, wsStore)
	if err != nil {
		t.Fatalf("FailedFamiliesOwingProof: %v", err)
	}

	if recorded, err := a.RecordStoreListing(ctx, wsHost, wsHolder, listing-1, wsStore, time.Now(), nil, owed, nil,
		nil); err != nil || recorded {
		t.Fatalf("a listing of an earlier registration answered %t, %v; want nothing recorded", recorded, err)
	}

	if _, err := a.RecordStoreListing(ctx, wsHost, wsHolder, listing, "ceph:other/pool", time.Now(), nil, owed, nil,
		nil); err == nil {
		t.Fatal("a listing of another store was handed a golden of this one to settle, and took it")
	}

	if charged, _ := goldenCharges(t, a); charged != 8<<30 {
		t.Fatalf("after listings that were not recorded the failed build is charged %d, want its 8 GiB", charged)
	}

	// NOR ONE OF A REGISTRATION BELOW THE WIRE THAT HOLDS ITS LISTING TO ITS STORE: it measures, and settles nothing.
	below := listingHostAt(t, a, GoldenDisksWireVersion)
	settle(t, a, below, nil)

	if charged, _ := goldenCharges(t, a); charged != 8<<30 {
		t.Fatalf("after a listing below the wire that holds it to its store the failed build is charged %d, want its "+
			"8 GiB", charged)
	}

	// NOR ONE NAMING A FAMILY WITH NO BUILDER.
	listing = listingHost(t, a)

	if _, err := a.RecordStoreListing(ctx, wsHost, wsHolder, listing, wsStore, time.Now(), nil, owed, []string{""},
		nil); err == nil {
		t.Fatal("a listing naming a family with no builder was recorded")
	}

	settle(t, a, listing, nil)

	if charged, unknown := goldenCharges(t, a); charged != 0 || unknown != 0 {
		t.Errorf("once a listing proved its family gone the failed build is charged %d (%d unknown), want nothing",
			charged, unknown)
	}

	if got := owing(t, a); len(got) != 0 {
		t.Errorf("once settled the failed goldens a listing would judge are %v, want none", got)
	}
}

// A GOLDEN THAT FAILED BEFORE MIGRATION 178 OWES NOTHING UNTIL A LISTING OF ITS STORE FINDS ITS FAMILY (#516
// stage 4b): a ledger written before this stage left it owing nothing, so an upgrade charges nothing the sweep
// already reclaimed; a family a listing reports still present, whatever deployment it says, owes its proof from
// then on.
func TestAGoldenThatFailedBeforeOwesNothingUntilAListingFindsItsFamily(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, _ := newWorkspaceAllocator(t)

	var failed []workspace.Golden

	for range 2 {
		g, b, epoch := failedBuild(t, a)

		if err := a.MarkComputeGone(ctx, b.ID, epoch, workspace.ProofTeardownStopped, ""); err != nil {
			t.Fatalf("MarkComputeGone: %v", err)
		}

		failed = append(failed, g)
	}

	legacy(t, a, 2)

	epoch := listingHost(t, a)
	listStore(t, a, epoch, nil, nil)

	if charged, unknown := goldenCharges(t, a); charged != 0 || unknown != 0 {
		t.Fatalf("goldens that failed before the migration are charged %d (%d unknown), want nothing", charged, unknown)
	}

	if got := owing(t, a); len(got) != 0 {
		t.Fatalf("goldens that failed before the migration are judged by a listing: %v", got)
	}

	// A LISTING FINDS THE FIRST ONE'S FAMILY STILL THERE, and not the second's, which the sweep took.
	settle(t, a, epoch, []string{failed[0].BuilderCompute})

	if charged, _ := goldenCharges(t, a); charged != 8<<30 {
		t.Fatalf("a failed golden whose family a listing found is charged %d, want its 8 GiB", charged)
	}

	if got := owing(t, a); !slices.Equal(got, []string{failed[0].ID}) {
		t.Errorf("the failed goldens owing a proof are %v, want the one a listing found, %s", got, failed[0].ID)
	}
}

// A GOLDEN THAT FAILED BEFORE MIGRATION 178 IS STILL CHARGED WHILE ITS BUILDER RUNS (#516 stage 4b), as before:
// owing nothing, its read disk is its running builder's, until that builder is proved gone.
func TestAGoldenThatFailedBeforeIsChargedWhileItsBuilderRuns(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, _ := newWorkspaceAllocator(t)
	_, b, epoch := failedBuild(t, a)

	legacy(t, a, 1)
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

// A FAILED GOLDEN IS NEVER A CHARGE THAT CANNOT BE TOLD, AND A FAILED BROWSER GOLDEN OWES NOTHING (#516 stage
// 4b): one whose disk was never read is charged nothing and refuses nothing, since a failed build may never have
// cloned anything; a browser golden holds nothing in a store.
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

	settle(t, a, listing, []string{unread.BuilderCompute})

	if charged, unknown := goldenCharges(t, a); charged != 8<<30 || unknown != 0 {
		t.Fatalf("with a failed golden of no read disk the goldens are charged %d (%d unknown), want the "+
			"published one's 8 GiB alone", charged, unknown)
	}

	if _, err := storageCreate(t, a, g, "beside", "octocat", 583231); err != nil {
		t.Errorf("a failed golden of no read disk refused a create: %v", err)
	}
}

// A FAILED GOLDEN IS SETTLED ONLY BY ITS OWN BUILDER'S ABSENCE (#516 stage 4b): a golden named with another's
// builder settles neither, whatever the listing holds.
func TestAFailedGoldenIsSettledOnlyByItsOwnBuildersAbsence(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, _ := newWorkspaceAllocator(t)

	var failed []workspace.Golden

	for range 2 {
		g, b, epoch := failedBuild(t, a)

		if err := a.MarkComputeGone(ctx, b.ID, epoch, workspace.ProofTeardownStopped, ""); err != nil {
			t.Fatalf("MarkComputeGone: %v", err)
		}

		failed = append(failed, g)
	}

	listing := listingHost(t, a)

	// EACH PAIRED WITH THE OTHER'S BUILDER; the listing holds the first's family and not the second's.
	swapped := []FailedFamily{
		{ID: failed[0].ID, Builder: failed[1].BuilderCompute, Store: wsStore},
		{ID: failed[1].ID, Builder: failed[0].BuilderCompute, Store: wsStore},
	}

	recorded, err := a.RecordStoreListing(ctx, wsHost, wsHolder, listing, wsStore, time.Now(), nil, swapped,
		[]string{failed[0].BuilderCompute}, nil)
	if err != nil || !recorded {
		t.Fatalf("RecordStoreListing: %t, %v", recorded, err)
	}

	if got := owing(t, a); !slices.Equal(got, []string{failed[0].ID, failed[1].ID}) &&
		!slices.Equal(got, []string{failed[1].ID, failed[0].ID}) {
		t.Errorf("after a listing handed goldens paired with each other's builders, those owing a proof are %v, "+
			"want both", got)
	}
}

// A FAILED BROWSER GOLDEN OWES NOTHING (#516 stage 4b): it holds nothing in a store, so neither its failing nor a
// listing naming its builder makes it owe a proof its family is gone.
func TestAFailedBrowserGoldenOwesNothing(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, _ := newWorkspaceAllocator(t)

	g, b, err := a.RequestGoldenBuild(ctx, GoldenBuildRequest{
		Scope: "acme/test", RepositoryID: 7777, Image: wsImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	owed := func() int64 {
		t.Helper()

		var n int64

		if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT family_owed FROM goldens WHERE id = $1`, g.ID).Scan(&n)
		}); err != nil {
			t.Fatalf("read family_owed: %v", err)
		}

		return n
	}

	// A BROWSER GOLDEN'S BUILD, as one placed for a browser site.
	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE goldens SET kind = 'browser' WHERE id = $1`, g.ID)
		if err != nil {
			return err
		}

		if n, err := res.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("making the golden a browser golden changed %d rows (%v)", n, err)
		}

		return nil
	}); err != nil {
		t.Fatalf("make the golden a browser golden: %v", err)
	}

	if err := a.FailGolden(ctx, g.ID, workspace.GoldenBuilding, "test"); err != nil {
		t.Fatalf("FailGolden: %v", err)
	}

	if got := owed(); got != 0 {
		t.Fatalf("a failed browser golden owes %d, want nothing", got)
	}

	if err := a.MarkComputeGone(ctx, b.ID, b.Epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	settle(t, a, listingHost(t, a), []string{g.BuilderCompute})

	if got := owed(); got != 0 {
		t.Errorf("a failed browser golden a listing named owes %d, want nothing", got)
	}
}

// A FAILED GOLDEN'S BUILDER IS PROVED GONE ONLY BY ITS OWN COMPUTE ROW (#516 stage 4b): a row of another kind, or of
// another golden, under its builder's id, proves nothing, and the golden stays charged, no listing judging it.
func TestAFailedGoldensBuilderIsProvedGoneOnlyByItsOwnRow(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, set string
	}{
		{"a row of another kind", `UPDATE workspace_computes SET kind = 'workspace' WHERE id = $1`},
		{"a row of another golden", `UPDATE workspace_computes SET golden_id = 'another' WHERE id = $1`},
	} {
		ctx := t.Context()
		a, _ := newWorkspaceAllocator(t)
		_, b, epoch := failedBuild(t, a)

		if err := a.MarkComputeGone(ctx, b.ID, epoch, workspace.ProofTeardownStopped, ""); err != nil {
			t.Fatalf("%s: MarkComputeGone: %v", tc.name, err)
		}

		if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
			res, err := tx.ExecContext(ctx, tc.set, b.ID)
			if err != nil {
				return err
			}

			if n, err := res.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("%s: the fixture changed %d rows (%v), want 1", tc.name, n, err)
			}

			return nil
		}); err != nil {
			t.Fatalf("%s: write the fixture: %v", tc.name, err)
		}

		if got := owing(t, a); len(got) != 0 {
			t.Errorf("%s: a listing would judge %v, want none", tc.name, got)
		}

		settle(t, a, listingHost(t, a), nil)

		if charged, _ := goldenCharges(t, a); charged != 8<<30 {
			t.Errorf("%s: the failed golden is charged %d, want its 8 GiB", tc.name, charged)
		}
	}
}
