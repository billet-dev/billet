package alloc

import (
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// A HOME'S REMOVAL IS ADMITTED ONLY WHILE NOTHING HOLDS IT, AND OPEN UNTIL IT IS PROVED
// DONE (#1465): an owner with a workspace that is not destroyed is refused, naming it; one
// with none is admitted, and asking again resumes that removal rather than beginning a
// second; what an attempt could not tell leaves it open; once finished it is kept as the
// removal's record, and a later removal is a new one.
func TestAHomesRemovalIsAdmittedOnlyWhileNothingHoldsIt(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	runningWorkspace(t, a, g, "held")
	ctx := t.Context()

	// THE WORKSPACE'S OWNER (createWorkspace's ids) STILL HOLDS THEIR HOME.
	if _, err := a.BeginHomeRemoval(ctx, 9919, 583231, config.HomesCephFS, "operator"); !errors.Is(err,
		ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "1 workspace(s) that are not destroyed") {
		t.Fatalf("a removal while the owner's workspace runs answered %v; want it refused, naming the workspace", err)
	}

	if _, open, err := a.OpenHomeRemoval(ctx, 9919, 583231); err != nil || open {
		t.Fatalf("a refused removal left an open record: %t, %v", open, err)
	}

	r, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesCephFS, "operator")
	if err != nil || !r.Open || r.ID == "" || r.Org != 41 || r.User != 42 || r.Backend != config.HomesCephFS {
		t.Fatalf("an owner holding nothing was answered %+v, %v; want an open removal", r, err)
	}

	again, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesCephFS, "someone else")
	if err != nil || again.ID != r.ID || again.RequestedBy != "operator" {
		t.Fatalf("asking again answered %+v, %v; want the open removal %s resumed", again, err, r.ID)
	}

	if _, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesEFS, "operator"); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Fatalf("an open cephfs removal resumed on efs answered %v; want it refused", err)
	}

	if err := a.NoteHomeRemoval(ctx, r.ID, "the cluster could not tell"); err != nil {
		t.Fatalf("NoteHomeRemoval: %v", err)
	}

	open, found, err := a.OpenHomeRemoval(ctx, 41, 42)
	if err != nil || !found || open.Detail != "the cluster could not tell" {
		t.Fatalf("a removal that could not tell reads %+v, %t, %v; want it open with its words", open, found, err)
	}

	if err := a.FinishHomeRemoval(ctx, r.ID, "removed"); err != nil {
		t.Fatalf("FinishHomeRemoval: %v", err)
	}

	if err := a.FinishHomeRemoval(ctx, r.ID, "removed again"); err == nil {
		t.Fatal("a finished removal was finished again")
	}

	if _, found, err := a.OpenHomeRemoval(ctx, 41, 42); err != nil || found {
		t.Fatalf("a finished removal still reads open: %t, %v", found, err)
	}

	next, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesEFS, "operator")
	if err != nil || next.ID == r.ID {
		t.Fatalf("a removal after a finished one answered %+v, %v; want a new one", next, err)
	}

	all, err := a.HomeRemovals(ctx, 41, 42, 10)
	if err != nil || len(all) != 2 || all[0].ID != next.ID || all[1].ID != r.ID || all[1].Open ||
		all[1].Detail != "removed" || all[1].FinishedAt == "" {
		t.Fatalf("HomeRemovals = %+v, %v; want the open one, then the finished one with its words", all, err)
	}
}

// A COMPUTE KEY STILL OWED ITS REVOCATION REFUSES THE REMOVAL: the key reaches the home
// until the control plane revokes it.
func TestAnOwedHomeKeyRefusesTheRemoval(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	_, c := runningWorkspace(t, a, g, "keyed")
	ctx := t.Context()

	if err := a.RecordComputeHome(ctx, c.ID, homePlace, homeEntity, 51, 52); err != nil {
		t.Fatalf("RecordComputeHome: %v", err)
	}

	if _, err := a.BeginHomeRemoval(ctx, 51, 52, config.HomesCephFS, "operator"); !errors.Is(err,
		ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "still owed their revocation") {
		t.Fatalf("a removal with a key owed answered %v; want it refused, naming the key", err)
	}
}

// AN OWNER WHO IS NOT GITHUB'S IDS, A BACKEND THAT IS NOT ONE, AND NO ONE ASKING ARE
// REFUSED BEFORE ANYTHING IS READ.
func TestAHomesRemovalNamesItsOwnerBackendAndAsker(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	for _, c := range []struct {
		org, user   int64
		backend, by string
	}{
		{0, 1, config.HomesCephFS, "operator"},
		{1, 0, config.HomesCephFS, "operator"},
		{1, 1, "nfs", "operator"},
		{1, 1, config.HomesCephFS, " "},
		{1, 1, config.HomesCephFS, strings.Repeat("x", 257)},
	} {
		if _, err := a.BeginHomeRemoval(ctx, c.org, c.user, c.backend, c.by); !errors.Is(err,
			ErrHomeRemovalRefused) {
			t.Errorf("BeginHomeRemoval(%d, %d, %q, asker of %d bytes) answered %v; want it refused", c.org, c.user, c.backend,
				len(c.by), err)
		}
	}

	if got := boundRemovalDetail(strings.Repeat("é", 400)); len(got) > maxHomeRemovalDetail ||
		!strings.HasPrefix(strings.Repeat("é", 400), got) || len(got)%2 != 0 {
		t.Errorf("a long detail was bound to %d bytes, not at a rune", len(got))
	}
}
