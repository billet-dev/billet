package alloc

import (
	"strings"
	"testing"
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

	listed, err := a.Goldens(ctx, false, 10)
	if err != nil || len(listed) != 1 || listed[0].BarrierRevision != 12 {
		t.Errorf("the goldens listed %+v (%v), want one at revision 12", listed, err)
	}

	published, err := a.PublishedGoldens(ctx)
	if err != nil || len(published) != 1 || published[0].BarrierRevision != 12 {
		t.Errorf("the published goldens %+v (%v), want one at revision 12", published, err)
	}
}
