package alloc

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/workspace"
)

// A GOLDEN'S REVISION IS RECORDED OVER COULD-NOT-TELL ALONE, AND NEVER CHANGED (#1321): what its
// forks prove is one number, so a second answer, whatever it says, records nothing, and a zero
// records nothing; every read of the golden says it.
func TestAGoldensRevisionIsRecordedOnceAndRead(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	if g.BarrierRevision != 0 {
		t.Fatalf("a golden captured without a revision reads %d, want could-not-tell", g.BarrierRevision)
	}

	if recorded, err := a.RecordGoldenRevision(ctx, g.ID, 0); err != nil || recorded {
		t.Errorf("a zero recorded %t (%v), want nothing", recorded, err)
	}

	if recorded, err := a.RecordGoldenRevision(ctx, g.ID, 12); err != nil || !recorded {
		t.Fatalf("the first revision recorded %t (%v), want it recorded", recorded, err)
	}

	if recorded, err := a.RecordGoldenRevision(ctx, g.ID, 13); err != nil || recorded {
		t.Errorf("a second revision recorded %t (%v), want nothing changed", recorded, err)
	}

	if recorded, err := a.RecordGoldenRevision(ctx, strings.Repeat("9", 32), 12); err != nil || recorded {
		t.Errorf("a golden there is not recorded %t (%v), want nothing and no error", recorded, err)
	}

	got, err := a.Golden(ctx, g.ID)
	if err != nil || got.BarrierRevision != 12 {
		t.Errorf("the golden reads revision %d (%v), want 12", got.BarrierRevision, err)
	}

	// A SEALED DEPLOYMENT RECORDS NOTHING, as it writes nothing else.
	other := publishedGolden(t, a, epoch)
	seal(t, a)

	if recorded, err := a.RecordGoldenRevision(ctx, other.ID, 12); err == nil || recorded {
		t.Errorf("a sealed deployment recorded %t (%v), want refused", recorded, err)
	}

	if back, err := a.Golden(ctx, other.ID); err != nil || back.BarrierRevision != 0 {
		t.Errorf("after a sealed deployment's record the golden reads %d (%v), want could-not-tell",
			back.BarrierRevision, err)
	}

	listed, err := a.Goldens(ctx, false, 10)
	if err != nil || len(listed) != 2 || revisionOf(listed, g.ID) != 12 {
		t.Errorf("the goldens listed %+v (%v), want %s at revision 12", listed, err, g.ID)
	}

	published, err := a.PublishedGoldens(ctx)
	if err != nil || len(published) != 2 || revisionOf(published, g.ID) != 12 {
		t.Errorf("the published goldens %+v (%v), want %s at revision 12", published, err, g.ID)
	}
}

// revisionOf is golden id's revision among list, -1 when it is not there.
func revisionOf(list []workspace.Golden, id string) int {
	for i := range list {
		if list[i].ID == id {
			return list[i].BarrierRevision
		}
	}

	return -1
}
