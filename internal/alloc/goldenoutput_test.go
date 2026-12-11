package alloc

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/billet-dev/billet/internal/workspace"
)

// WHAT AN UNFIT BUILD SAID IS KEPT BESIDE ITS FAILURE, IN ITS TRANSACTION, the first kept: the
// golden fails with its detail, the output is read back with when it was kept, a second failure
// replaces neither, an output past maxGoldenBuildOutput keeps its last bytes at a character's
// start, and a golden that kept none reads as none.
func TestWhatAnUnfitBuildSaidIsKeptBesideItsFailure(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	r, _, err := a.RecordGoldenRequest(ctx, asking(""))
	if err != nil {
		t.Fatal(err)
	}

	g, err := a.ApproveGoldenRequest(ctx, r.ID, rebuildRequest(t, appCommit), "pre-approved")
	if err != nil {
		t.Fatal(err)
	}

	if output, at, err := a.GoldenBuildOutput(ctx, g.ID); output != "" || at != "" || err != nil {
		t.Fatalf("a golden still building kept %q at %q (%v), want none", output, at, err)
	}

	// A FAILURE THE LEDGER REFUSES KEEPS NOTHING: its output is written in the move's own
	// transaction, so a golden not in the state named is neither failed nor given an output.
	if err := a.FailGoldenWithOutput(ctx, g.ID, workspace.GoldenPublished, "refused", "kept by a refused move"); err == nil {
		t.Fatal("a failure from a state the golden is not in was taken")
	}

	if output, _, err := a.GoldenBuildOutput(ctx, g.ID); output != "" || err != nil {
		t.Fatalf("a refused failure kept %q (%v), want none", output, err)
	}

	said := "dropped" + strings.Repeat("é", maxGoldenBuildOutput)

	if err := a.FailGoldenWithOutput(ctx, g.ID, workspace.GoldenBuilding, "its guest refused at its hold: build",
		said); err != nil {
		t.Fatal(err)
	}

	got, err := a.Golden(ctx, g.ID)
	if err != nil || got.State != workspace.GoldenFailed || got.Detail != "its guest refused at its hold: build" {
		t.Fatalf("the golden is %s (%q, %v), want failed with its detail", got.State, got.Detail, err)
	}

	output, at, err := a.GoldenBuildOutput(ctx, g.ID)
	if err != nil || at == "" || len(output) > maxGoldenBuildOutput || len(output) < maxGoldenBuildOutput-1 ||
		!utf8.ValidString(output) || strings.Contains(output, "dropped") {
		t.Fatalf("the golden kept %d bytes (valid %t) at %q (%v), want its last %d at a character's start",
			len(output), utf8.ValidString(output), at, err, maxGoldenBuildOutput)
	}

	if err := a.FailGoldenWithOutput(ctx, g.ID, workspace.GoldenBuilding, "another", "another output"); err != nil {
		t.Fatal(err)
	}

	if again, _, err := a.GoldenBuildOutput(ctx, g.ID); err != nil || again != output {
		t.Fatalf("a second failure left %q (%v), want the first kept", again, err)
	}
}
