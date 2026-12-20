package workspacectl

import (
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// A BUILD REFUSED FOR STORAGE IS HELD UNTIL ROOM IS FREED, IT IS OWED ANEW, OR ITS BOUND PASSES (#516 stage 4c),
// never asked again on a pass that freed nothing: what the limit sums is read at the refusal and again at each
// pass, and only less of it, or fewer charges of a size the ledger cannot tell, lets it go.
func TestABuildRefusedForStorageIsHeldUntilRoomIsFreed(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	now := time.Now()

	a, g, b, epoch := limitedBuildAt(t, alloc.StorageLimits{Deployment: int64(config.TiB)},
		nodeapi.VersionGoldenRootHold)

	// ITS STORE LISTED, so its goldens are held to the limit, and A BUILD CHARGED 8 GIB, which its refusal below
	// frees.
	if recorded, err := a.RecordStoreListing(ctx, netHost, "one", epoch, netStore, now, nil, nil, nil,
		nil); err != nil || !recorded {
		t.Fatalf("RecordStoreListing: %t, %v", recorded, err)
	}

	if err := a.RecordGoldenDiskBytes(ctx, g.ID, 8<<30); err != nil {
		t.Fatal(err)
	}

	if charges, err := a.WorkspaceStorageCharges(ctx); err != nil || charges.Total() != 8<<30 {
		t.Fatalf("the build is charged %d all told (%v), want 8 GiB", charges.Total(), err)
	}

	h := newStorageHolds()

	hold := func() {
		t.Helper()

		if err := h.hold(ctx, a, "k", "owed", now.Add(time.Hour)); err != nil {
			t.Fatalf("hold: %v", err)
		}
	}

	holds := func(owed string, at time.Time) bool {
		t.Helper()

		held, err := h.holds(ctx, a, "k", owed, at)
		if err != nil {
			t.Fatalf("holds: %v", err)
		}

		return held
	}

	hold()

	if !holds("owed", now) || !holds("owed", now.Add(time.Minute)) {
		t.Fatal("a build refused for storage was let go with nothing freed")
	}

	if holds("owed anew", now) {
		t.Error("a build owed anew was held")
	}

	hold()

	if holds("owed", now.Add(2*time.Hour)) {
		t.Error("a build past its bound was held")
	}

	hold()

	if held, err := h.holds(ctx, a, "unheld", "owed", now); err != nil || held {
		t.Errorf("a build never refused is held %t (%v)", held, err)
	}

	// A BASELINE THAT COULD NOT BE READ AT THE REFUSAL holds, and is read at the next pass, so room freed after it
	// still lets the build go.
	h.held["k"] = storageMark{charged: -1, until: now.Add(time.Hour), owed: "owed"}

	if !holds("owed", now) {
		t.Fatal("a build whose baseline could not be read was let go")
	}

	// ROOM FREED: its 8 GiB charge ends with its builder's refusal.
	epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, "one")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.RefuseGoldenBuildForRoot(ctx, b.ID, epoch, "store_mismatch", alloc.RootRefusal{}, "test"); err != nil {
		t.Fatal(err)
	}

	if holds("owed", now) {
		t.Error("a build refused for storage was held after room was freed")
	}

	if len(h.held) != 0 {
		t.Errorf("holds let go are still kept: %v", h.held)
	}
}
