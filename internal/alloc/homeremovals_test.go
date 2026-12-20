package alloc

import (
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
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
	if _, err := a.BeginHomeRemoval(ctx, 9919, 583231, config.HomesCephFS, testPlace, "", "operator"); !errors.Is(err,
		ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "1 workspace(s) that are not destroyed") {
		t.Fatalf("a removal while the owner's workspace runs answered %v; want it refused, naming the workspace", err)
	}

	if _, open, err := a.OpenHomeRemoval(ctx, 9919, 583231); err != nil || open {
		t.Fatalf("a refused removal left an open record: %t, %v", open, err)
	}

	r, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesCephFS, testPlace, "", "operator")
	if err != nil || !r.Open || r.ID == "" || r.Org != 41 || r.User != 42 || r.Backend != config.HomesCephFS {
		t.Fatalf("an owner holding nothing was answered %+v, %v; want an open removal", r, err)
	}

	again, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesCephFS, testPlace, "", "someone else")
	if err != nil || again.ID != r.ID || again.RequestedBy != "operator" {
		t.Fatalf("asking again answered %+v, %v; want the open removal %s resumed", again, err, r.ID)
	}

	if _, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesEFS, testPlace, "fsap-0123456789abcdef0", "operator"); !errors.Is(err,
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

	if err := a.FinishHomeRemoval(ctx, r.ID, "operator ana", "removed"); err != nil {
		t.Fatalf("FinishHomeRemoval: %v", err)
	}

	if err := a.FinishHomeRemoval(ctx, r.ID, "operator ana", "removed again"); err == nil {
		t.Fatal("a finished removal was finished again")
	}

	if _, found, err := a.OpenHomeRemoval(ctx, 41, 42); err != nil || found {
		t.Fatalf("a finished removal still reads open: %t, %v", found, err)
	}

	next, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesEFS, testPlace, "fsap-0123456789abcdef0", "operator")
	if err != nil || next.ID == r.ID {
		t.Fatalf("a removal after a finished one answered %+v, %v; want a new one", next, err)
	}

	all, err := a.HomeRemovals(ctx, 41, 42, 10)
	if err != nil || len(all) != 2 || all[0].ID != next.ID || all[1].ID != r.ID || all[1].Open ||
		all[1].Detail != "removed" || all[1].FinishedAt == "" {
		t.Fatalf("HomeRemovals = %+v, %v; want the open one, then the finished one with its words", all, err)
	}
}

// testPlace is where a test's homes are reached.
const testPlace = "cephfs 3072f796 testhomes/testgrp"

// A REMOVAL IS RESUMED ONLY WHERE IT WAS BEGUN, AND AN OPERATOR MAY ABANDON ONE: another
// cluster's proof says nothing of the home, and an abandoned removal proved nothing.
func TestAHomesRemovalIsResumedOnlyWhereItWasBegun(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	r, err := a.BeginHomeRemoval(ctx, 71, 72, config.HomesCephFS, testPlace, "", "operator")
	if err != nil || r.Place != testPlace {
		t.Fatalf("BeginHomeRemoval = %+v, %v", r, err)
	}

	if _, err := a.BeginHomeRemoval(ctx, 71, 72, config.HomesCephFS, "cephfs another homes/billet", "",
		"operator"); !errors.Is(err, ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "abandon it") {
		t.Fatalf("a resume at another place answered %v; want it refused, saying to abandon it", err)
	}

	if err := a.AbandonHomeRemoval(ctx, r.ID, ""); err == nil {
		t.Fatal("an abandonment naming no operator was recorded")
	}

	if err := a.AbandonHomeRemoval(ctx, r.ID, "operator ana"); err != nil {
		t.Fatalf("AbandonHomeRemoval: %v", err)
	}

	all, err := a.HomeRemovals(ctx, 71, 72, 10)
	if err != nil || len(all) != 1 || all[0].Open || !all[0].Abandoned ||
		!strings.Contains(all[0].Detail, "abandoned by operator ana") || all[0].FinishedAt == "" {
		t.Fatalf("an abandoned removal reads %+v, %v", all, err)
	}

	if err := a.FinishHomeRemoval(ctx, r.ID, "operator ana", "removed"); err == nil {
		t.Fatal("an abandoned removal was finished")
	}

	if _, err := a.BeginHomeRemoval(ctx, 71, 72, config.HomesCephFS, "cephfs another homes/billet", "",
		"operator"); err != nil {
		t.Fatalf("a removal after an abandoned one answered %v", err)
	}
}

// NO KEY IS RECORDED UNDER AN OPEN REMOVAL, in the transaction that would record it: the key
// would outlive the home. And a key revoked is no refusal of a removal.
func TestNoHomeKeyIsRecordedUnderARemoval(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	_, c := runningWorkspace(t, a, g, "racing")
	ctx := t.Context()

	r, err := a.BeginHomeRemoval(ctx, 61, 62, config.HomesCephFS, testPlace, "", "operator")
	if err != nil {
		t.Fatalf("BeginHomeRemoval: %v", err)
	}

	if err := a.RecordComputeHome(ctx, c.ID, homePlace, homeEntity, 61, 62); !errors.Is(err, ErrHomeRemovalOpen) {
		t.Fatalf("a key recorded under removal %s answered %v; want ErrHomeRemovalOpen", r.ID, err)
	}

	if homes, err := a.ComputeHomes(ctx, c.ID); err != nil || len(homes) != 0 {
		t.Fatalf("a refused key left %+v, %v", homes, err)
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

	if _, err := a.BeginHomeRemoval(ctx, 51, 52, config.HomesCephFS, testPlace, "", "operator"); !errors.Is(err,
		ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "still owed their revocation") {
		t.Fatalf("a removal with a key owed answered %v; want it refused, naming the key", err)
	}

	// ONCE REVOKED, on its compute's proof, the key refuses nothing.
	if err := a.MarkComputeGone(ctx, c.ID, c.Epoch, workspace.ProofInventoryAbsent, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if err := a.MarkComputeHomeRevoked(ctx, c.ID, homePlace); err != nil {
		t.Fatalf("MarkComputeHomeRevoked: %v", err)
	}

	if _, err := a.BeginHomeRemoval(ctx, 51, 52, config.HomesCephFS, testPlace, "", "operator"); err != nil {
		t.Fatalf("a removal with its key revoked answered %v; want it admitted", err)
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
		if _, err := a.BeginHomeRemoval(ctx, c.org, c.user, c.backend, testPlace, "", c.by); !errors.Is(err,
			ErrHomeRemovalRefused) {
			t.Errorf("BeginHomeRemoval(%d, %d, %q, asker of %d bytes) answered %v; want it refused", c.org, c.user, c.backend,
				len(c.by), err)
		}
	}

	// A THREE-BYTE RUNE, so byte 512 falls inside one and the cut must step back; and a byte
	// no text column takes is replaced.
	long := strings.Repeat("€", 200)
	if got := boundRemovalDetail(long); len(got) > maxHomeRemovalDetail || !strings.HasPrefix(long, got) ||
		len(got)%3 != 0 || len(got) < maxHomeRemovalDetail-2 {
		t.Errorf("a long detail was bound to %d bytes, not at the last rune that fits", len(got))
	}

	if got := boundRemovalDetail("ceph said \xff"); got != "ceph said \uFFFD" {
		t.Errorf("an invalid byte was kept as %q", got)
	}

	if _, err := a.BeginHomeRemoval(ctx, 1, 1, config.HomesCephFS, "", "", "operator"); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Errorf("a removal naming no place answered %v", err)
	}
}

// AN EFS REMOVAL MOVES ONLY FORWARD, AND ONLY FROM WHERE IT WAS READ (#1465, migration 167): a
// dispatch is recorded only of an open removal at its phase and target; the home is recorded
// emptied only once, through its target; an abandonment is refused while a dispatch may still run,
// and taken once it may not; and nothing moves a removal that moved meanwhile.
func TestAnEFSRemovalMovesOnlyForwardFromWhereItWasRead(t *testing.T) {
	var (
		mu sync.Mutex
		at = time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	)

	clk := func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		return at
	}

	a, _ := newWorkspaceAllocator(t, WithClock(clk))
	ctx := t.Context()

	const (
		efsPlace = "efs us-west-2 fs-0123456789abcdef0"
		target   = "fsap-0123456789abcdef0"
	)

	r, err := a.BeginHomeRemoval(ctx, 91, 1, config.HomesEFS, efsPlace, target, "operator")
	if err != nil || r.Target != target || r.Phase != HomeRemovalAdmitted || r.AttemptedUntil != "" {
		t.Fatalf("BeginHomeRemoval = %+v, %v; want it bound to %s, admitted, never attempted", r, err, target)
	}

	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()

		at = at.Add(d)
	}

	abandon := func(id string) error { return a.AbandonHomeRemoval(ctx, id, "operator ana") }

	const elsewhere = "fsap-00000000000000000"

	// NO STEP WITHOUT A CLAIM.
	if err := a.AttemptHomeRemoval(ctx, r.ID, HomeRemovalAdmitted, target, "run-a", clk().Add(time.Hour)); err == nil {
		t.Fatal("a step was recorded of a run that claimed nothing")
	}

	if err := a.ClaimHomeRemovalRun(ctx, r.ID, target, "run-a", clk().Add(2*time.Minute)); err != nil {
		t.Fatalf("ClaimHomeRemovalRun: %v", err)
	}

	for name, step := range map[string]func() error{
		"at a phase it is not at": func() error {
			return a.AttemptHomeRemoval(ctx, r.ID, HomeRemovalEmptied, target, "run-a", clk().Add(time.Hour))
		},
		"through another access point": func() error {
			return a.AttemptHomeRemoval(ctx, r.ID, HomeRemovalAdmitted, elsewhere, "run-a", clk().Add(time.Hour))
		},
		"of a run that does not hold it": func() error {
			return a.AttemptHomeRemoval(ctx, r.ID, HomeRemovalAdmitted, target, "run-b", clk().Add(time.Hour))
		},
	} {
		if err := step(); !errors.Is(err, ErrHomeRemovalRefused) {
			t.Fatalf("a dispatch %s answered %v; want it refused", name, err)
		}
	}

	if err := a.AttemptHomeRemoval(ctx, r.ID, HomeRemovalAdmitted, target, "run-a", clk().Add(time.Hour)); err != nil {
		t.Fatalf("AttemptHomeRemoval: %v", err)
	}

	// A DISPATCH THAT MAY STILL RUN refuses the abandonment, saying until when.
	if err := abandon(r.ID); !errors.Is(err, ErrHomeRemovalRefused) ||
		!strings.Contains(err.Error(), "may still be emptying") {
		t.Fatalf("an abandonment while a dispatch may run answered %v; want it refused", err)
	}

	if err := a.MarkHomeRemovalEmptied(ctx, r.ID, elsewhere, "run-a", "emptied"); err == nil {
		t.Fatal("a home was recorded emptied through another access point than the removal's")
	}

	if err := a.MarkHomeRemovalEmptied(ctx, r.ID, target, "run-b", "emptied"); err == nil {
		t.Fatal("a home was recorded emptied by a run that does not hold the removal")
	}

	if err := a.MarkHomeRemovalEmptied(ctx, r.ID, target, "run-a", "a node read it back empty"); err != nil {
		t.Fatalf("MarkHomeRemovalEmptied: %v", err)
	}

	if err := a.MarkHomeRemovalEmptied(ctx, r.ID, target, "run-a", "again"); err == nil {
		t.Fatal("a home was recorded emptied twice")
	}

	got, err := a.HomeRemovals(ctx, 91, 1, 10)
	if err != nil || len(got) != 1 || got[0].Phase != HomeRemovalEmptied || got[0].Detail != "a node read it back empty" ||
		got[0].Run != "run-a" {
		t.Fatalf("the emptied removal reads %+v, %v", got, err)
	}

	if err := a.ClaimHomeRemovalDeleting(ctx, r.ID, elsewhere, "run-a", clk().Add(2*time.Hour)); err == nil {
		t.Fatal("a delete was claimed through another access point than the removal's")
	}

	if err := a.ClaimHomeRemovalDeleting(ctx, r.ID, target, "run-b", clk().Add(2*time.Hour)); err == nil {
		t.Fatal("a delete was claimed by a run that does not hold the removal")
	}

	if err := a.ClaimHomeRemovalDeleting(ctx, r.ID, target, "run-a", clk().Add(2*time.Hour)); err != nil {
		t.Fatalf("ClaimHomeRemovalDeleting: %v", err)
	}

	// CLAIMED AGAIN BEFORE EVERY DELETE, and an earlier window never moves the fence back; one already
	// passed is refused.
	if err := a.ClaimHomeRemovalDeleting(ctx, r.ID, target, "run-a", clk().Add(time.Minute)); err != nil {
		t.Fatalf("a second claim of a delete: %v", err)
	}

	if err := a.ClaimHomeRemovalDeleting(ctx, r.ID, target, "run-a", clk()); !errors.Is(err, ErrHomeRemovalRefused) {
		t.Fatalf("a claim of a delete whose window already passed answered %v; want it refused", err)
	}

	// PAST THE SHORTER WINDOW, INSIDE THE LONGER: the fence kept the longer.
	advance(2 * time.Minute)

	if got, _, err := a.HomeRemoval(ctx, r.ID); err != nil || got.AttemptedUntil != ts(clk().Add(-2*time.Minute).Add(2*time.Hour)) {
		t.Fatalf("the delete's window reads %q, %v; want the two hours it was first claimed for", got.AttemptedUntil, err)
	}

	if err := abandon(r.ID); !errors.Is(err, ErrHomeRemovalRefused) || !strings.Contains(err.Error(),
		"deleting its access point") {
		t.Fatalf("an abandonment while a delete may run answered %v; want it refused, naming the delete", err)
	}

	// A RUN PAST ITS WINDOW SENDS NOTHING MORE, though it still holds the removal.
	advance(2*time.Hour + time.Second)

	if err := a.ClaimHomeRemovalDeleting(ctx, r.ID, target, "run-a", clk().Add(2*time.Minute)); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Fatalf("a run whose window passed claimed a delete: %v", err)
	}

	// ANOTHER RUN CLAIMS IT, and the first writes nothing more: no note, no finish.
	if err := a.ClaimHomeRemovalRun(ctx, r.ID, target, "run-b", clk().Add(2*time.Minute)); err != nil {
		t.Fatalf("a run once the first's window passed: %v", err)
	}

	if err := a.NoteHomeRemovalOfRun(ctx, r.ID, "run-a", "the first run's word"); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Errorf("a run that lost its claim noted the removal: %v", err)
	}

	if err := a.FinishHomeRemovalOfRun(ctx, r.ID, target, "run-a", "operator ana", "done"); !errors.Is(err, ErrHomeRemovalRefused) {
		t.Errorf("a run that lost its claim finished the removal: %v", err)
	}

	if err := a.NoteHomeRemovalOfRun(ctx, r.ID, "run-b", "the second run's word"); err != nil {
		t.Fatalf("the run that holds it noted it: %v", err)
	}

	if got, found, err := a.HomeRemoval(ctx, r.ID); err != nil || !found || !got.Open ||
		got.Phase != HomeRemovalDeleting || got.Detail != "the second run's word" || got.Run != "run-b" {
		t.Errorf("the removal reads %+v (%t, %v), want it open, deleting, the second run's", got, found, err)
	}

	// ITS WINDOW PASSED, A REMOVAL IS ABANDONED IN ANY PHASE, and one abandoned takes no step.
	advance(2*time.Minute + time.Second)

	if err := abandon(r.ID); err != nil {
		t.Fatalf("an abandonment once no run may run: %v", err)
	}

	if err := a.ClaimHomeRemovalRun(ctx, r.ID, target, "run-c", clk().Add(time.Minute)); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Fatalf("a run of an abandoned removal answered %v", err)
	}

	if err := a.FinishHomeRemovalOfRun(ctx, r.ID, target, "run-b", "operator ana", "done"); !errors.Is(err, ErrHomeRemovalRefused) {
		t.Errorf("an abandoned removal was finished: %v", err)
	}

	// A FENCE ONLY EXTENDS.
	other, err := a.BeginHomeRemoval(ctx, 91, 3, config.HomesEFS, efsPlace, target, "operator")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.ClaimHomeRemovalRun(ctx, other.ID, target, "run-d", clk().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	if err := a.AttemptHomeRemoval(ctx, other.ID, HomeRemovalAdmitted, target, "run-d", clk().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	// PAST THE SHORTER WINDOW, INSIDE THE LONGER: only a fence that kept the longer refuses.
	advance(2 * time.Minute)

	if err := abandon(other.ID); !errors.Is(err, ErrHomeRemovalRefused) {
		t.Fatalf("a later dispatch's earlier fence moved the fence back: abandonment answered %v", err)
	}

	// A RESUME FINDING ANOTHER ACCESS POINT IS REFUSED, never bound to it.
	if _, err := a.BeginHomeRemoval(ctx, 91, 3, config.HomesEFS, efsPlace, "fsap-0123456789abcdef9",
		"operator"); !errors.Is(err, ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "bound to") {
		t.Fatalf("a resume finding another access point answered %v; want it refused", err)
	}

	// NOTHING TO REMOVE is done in the transaction that admits it.
	none, err := a.BeginHomeRemoval(ctx, 91, 5, config.HomesEFS, efsPlace, "", "operator")
	if err != nil || none.Open || !none.Removed || !strings.Contains(none.Detail, "nothing to remove") {
		t.Fatalf("a removal of nothing reads %+v, %v; want it done", none, err)
	}

	if _, err := none.Window(); err != nil {
		t.Fatalf("a removal of nothing, as its admission answers it, reads %v; want it as the ledger writes one", err)
	}

	if _, open, err := a.OpenHomeRemoval(ctx, 91, 5); err != nil || open {
		t.Fatalf("a removal of nothing was left open: %t, %v", open, err)
	}

	// NOTHING TO REMOVE IS PROVED AGAIN WHERE IT IS RECORDED: an owner the ledger gave a uid, or an
	// access point, since the admission looked is refused, nothing opened.
	if _, err := a.EFSHomeUID(ctx, 91, 7, EFSUIDRequest{Range: config.UIDRange{First: 5000, Last: 6000}}); err != nil {
		t.Fatal(err)
	}

	if err := a.RecordEFSHomeAccessPoint(ctx, "fs-0123456789abcdef0", 91, 8, EFSHomeAccessPoint{
		ID: target, ARN: "arn:aws:elasticfilesystem:us-west-2:000000000000:access-point/" + target,
	}); err != nil {
		t.Fatal(err)
	}

	for user, why := range map[int64]string{7: "uid", 8: "access point recorded"} {
		if r, err := a.BeginHomeRemoval(ctx, 91, user, config.HomesEFS, efsPlace, "", "operator"); !errors.Is(err,
			ErrHomeRemovalRefused) || !strings.Contains(err.Error(), why) {
			t.Errorf("a removal of nothing for an owner with a %s: %+v, %v; want it refused", why, r, err)
		}

		if all, err := a.HomeRemovals(ctx, 91, user, 10); err != nil || len(all) != 0 {
			t.Errorf("a refused removal of nothing for an owner with a %s recorded %+v, %v", why, all, err)
		}
	}

	// A TARGET IS AN EFS REMOVAL'S, by an access point's id.
	if _, err := a.BeginHomeRemoval(ctx, 91, 2, config.HomesCephFS, testPlace, target, "operator"); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Errorf("a CephFS removal naming an access point answered %v", err)
	}

	if _, err := a.BeginHomeRemoval(ctx, 91, 2, config.HomesEFS, efsPlace, "/homes/91/2", "operator"); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Errorf("an EFS removal naming a path for its access point answered %v", err)
	}
}

// A RUN OF A REMOVAL IS ITS OPERATOR'S ALONE WHILE IT RUNS (#1465): claimed only once no step of another
// run may still run, so two runs never overlap; refused for another target and for a removal finished;
// and an abandonment waits out the run's first step as it does any other.
func TestARunOfARemovalIsItsOperatorsAloneWhileItRuns(t *testing.T) {
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	a, _ := newWorkspaceAllocator(t, WithClock(func() time.Time { return at }))
	ctx := t.Context()

	const (
		efsPlace = "efs us-west-2 fs-0123456789abcdef0"
		target   = "fsap-0123456789abcdef0"
	)

	r, err := a.BeginHomeRemoval(ctx, 92, 1, config.HomesEFS, efsPlace, target, "operator")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.ClaimHomeRemovalRun(ctx, r.ID, target, "run-a", at.Add(2*time.Minute)); err != nil {
		t.Fatalf("a first run: %v", err)
	}

	if err := a.ClaimHomeRemovalRun(ctx, r.ID, target, "run-a", at.Add(2*time.Minute)); !errors.Is(err,
		ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "another run") {
		t.Fatalf("a second run while the first may run answered %v; want it refused", err)
	}

	if err := a.AbandonHomeRemoval(ctx, r.ID, "operator ana"); !errors.Is(err, ErrHomeRemovalRefused) {
		t.Fatalf("an abandonment while a run may run answered %v; want it refused", err)
	}

	at = at.Add(2*time.Minute + time.Second)

	if err := a.ClaimHomeRemovalRun(ctx, r.ID, "fsap-0123456789abcdef9", "run-b", at.Add(2*time.Minute)); !errors.Is(err,
		ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "bound to") {
		t.Fatalf("a run through another access point answered %v; want it refused", err)
	}

	if err := a.ClaimHomeRemovalRun(ctx, r.ID, target, "run-a", at.Add(2*time.Minute)); err != nil {
		t.Fatalf("a run once the last one's window passed: %v", err)
	}

	at = at.Add(2*time.Minute + time.Second)

	if err := a.AbandonHomeRemoval(ctx, r.ID, "operator ana"); err != nil {
		t.Fatalf("an abandonment once no run may run: %v", err)
	}

	if err := a.ClaimHomeRemovalRun(ctx, r.ID, target, "run-a", at.Add(2*time.Minute)); !errors.Is(err,
		ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "not open") {
		t.Fatalf("a run of an abandoned removal answered %v; want it refused", err)
	}
}

// AN ABANDON IS TAKEN ONLY WHILE IT HOLDS THE REMOVAL (#1465): under its own claim, not yet passed; a
// ledger put back to before it claimed the removal, or a claim of its that passed, abandons nothing.
func TestAnAbandonIsTakenOnlyWhileItHoldsTheRemoval(t *testing.T) {
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	a, _ := newWorkspaceAllocator(t, WithClock(func() time.Time { return at }))
	ctx := t.Context()

	const target = "fsap-0123456789abcdef0"

	r, err := a.BeginHomeRemoval(ctx, 93, 1, config.HomesEFS, "efs us-west-2 fs-0123456789abcdef0", target,
		"operator")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.ClaimHomeRemovalRun(ctx, r.ID, target, "run-a", at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	at = at.Add(2 * time.Minute)

	// THE ABANDON'S OWN CLAIM.
	if err := a.ClaimHomeRemovalRun(ctx, r.ID, target, AbandonRunPrefix+"1", at.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}

	held, _, err := a.HomeRemoval(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}

	mark := HomeRemovalMark{Run: held.Run, AttemptedUntil: held.AttemptedUntil}

	// A RUN IS REFUSED WHILE THE ABANDON HOLDS IT.
	if err := a.ClaimHomeRemovalRun(ctx, r.ID, target, "run-b", at.Add(time.Minute)); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Fatalf("a run while the abandon holds the removal answered %v; want it refused", err)
	}

	// ANOTHER RUN UNDER THE CLAIM'S OWN WINDOW abandons nothing: the run is the claim's as much as its window.
	if err := a.AbandonHomeRemovalHeld(ctx, r.ID, "operator ana", HomeRemovalMark{Run: AbandonRunPrefix + "other",
		AttemptedUntil: held.AttemptedUntil}); !errors.Is(err, ErrHomeRemovalRefused) {
		t.Fatalf("an abandon under another abandon's name answered %v; want it refused", err)
	}

	// ITS RUN UNDER ANOTHER WINDOW, or no mark at all, abandons nothing.
	if err := a.AbandonHomeRemovalHeld(ctx, r.ID, "operator ana", HomeRemovalMark{Run: held.Run,
		AttemptedUntil: ts(at.Add(3 * time.Minute))}); !errors.Is(err, ErrHomeRemovalRefused) {
		t.Fatalf("an abandon under its run with another window answered %v; want it refused", err)
	}

	if err := a.AbandonHomeRemovalHeld(ctx, r.ID, "operator ana", HomeRemovalMark{}); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Fatalf("an abandon with no mark answered %v; want it refused", err)
	}

	// ANOTHER CLAIM'S MARK, as a ledger put back to before the abandon's claim would hold, abandons nothing.
	if err := a.AbandonHomeRemovalHeld(ctx, r.ID, "operator ana", HomeRemovalMark{Run: AbandonRunPrefix + "earlier",
		AttemptedUntil: ts(at.Add(-time.Minute))}); !errors.Is(err, ErrHomeRemovalRefused) {
		t.Fatalf("an abandon under another's claim answered %v; want it refused", err)
	}

	// ITS CLAIM PASSED, it abandons nothing.
	late := at
	at = at.Add(5 * time.Minute)

	if err := a.AbandonHomeRemovalHeld(ctx, r.ID, "operator ana", mark); !errors.Is(err, ErrHomeRemovalRefused) {
		t.Fatalf("an abandon whose claim passed answered %v; want it refused", err)
	}

	if got, _, err := a.HomeRemoval(ctx, r.ID); err != nil || !got.Open {
		t.Fatalf("the removal reads %+v, %v; want it open", got, err)
	}

	// UNDER ITS CLAIM, it is abandoned.
	at = late.Add(3 * time.Minute)

	if err := a.AbandonHomeRemovalHeld(ctx, r.ID, "operator ana", mark); err != nil {
		t.Fatalf("an abandon under its own claim: %v", err)
	}
}

// A ROW THIS LEDGER NEVER WROTE IS NEVER CLAIMED (#1465): a window that does not read, or a phase none of
// the three, is could-not-tell, so no run claims it and no step is taken of a phase none of them.
func TestARowThisLedgerNeverWroteIsNeverClaimed(t *testing.T) {
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	a, _ := newWorkspaceAllocator(t, WithClock(func() time.Time { return at }))
	ctx := t.Context()

	const target = "fsap-0123456789abcdef0"

	user := int64(0)

	// damaged is a removal claimed by run-a for a minute, if claimed, then set as set says.
	damaged := func(claimed bool, set string) string {
		t.Helper()

		user++

		r, err := a.BeginHomeRemoval(ctx, 94, user, config.HomesEFS, "efs us-west-2 fs-0123456789abcdef0", target,
			"operator")
		if err != nil {
			t.Fatal(err)
		}

		if claimed {
			if err := a.ClaimHomeRemovalRun(ctx, r.ID, target, "run-a", at.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
		}

		if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, set, r.ID)

			return err
		}); err != nil {
			t.Fatal(err)
		}

		return r.ID
	}

	for name, set := range map[string]string{
		"a window that does not read": `UPDATE home_removals SET attempted_until = '2026-01-01 garbage', run = 'x' ` +
			`WHERE id = $1`,
		// ONE MINUTE AHEAD, BUT SORTING BEFORE NOW AS TEXT.
		"a window in another zone": `UPDATE home_removals SET attempted_until = '2026-12-02T01:01:00.000000000-08:00', ` +
			`run = 'x' WHERE id = $1`,
		"a phase none of the three": `UPDATE home_removals SET phase = '' WHERE id = $1`,
		"a window without a run": `UPDATE home_removals SET attempted_until = '2026-12-01T09:00:00.000000000Z' ` +
			`WHERE id = $1`,
		"a run without a window":         `UPDATE home_removals SET run = 'x' WHERE id = $1`,
		"emptied, no run held it":        `UPDATE home_removals SET phase = 'emptied' WHERE id = $1`,
		"deleting, no run held it":       `UPDATE home_removals SET phase = 'deleting' WHERE id = $1`,
		"open, bound to nothing":         `UPDATE home_removals SET target = '' WHERE id = $1`,
		"another backend, an EFS target": `UPDATE home_removals SET backend = 'cephfs' WHERE id = $1`,
		"an access point no id":          `UPDATE home_removals SET target = '/homes/94/1' WHERE id = $1`,
	} {
		id := damaged(false, set)

		if err := a.ClaimHomeRemovalRun(ctx, id, target, "run-b", at.Add(time.Minute)); !errors.Is(err,
			ErrHomeRemovalDamaged) {
			t.Errorf("a claim of %s answered %v; want it refused, damaged", name, err)
		}

		if err := a.AbandonHomeRemoval(ctx, id, "operator ana"); !errors.Is(err, ErrHomeRemovalDamaged) {
			t.Errorf("an abandon of %s answered %v; want it refused, damaged", name, err)
		}
	}

	// A RUN THAT HOLDS A REMOVAL DAMAGED SINCE takes no step of it, a delete's claim among them.
	for name, set := range map[string]string{
		"its phase blanked":  `UPDATE home_removals SET phase = '' WHERE id = $1`,
		"its window garbled": `UPDATE home_removals SET attempted_until = '9999-garbage' WHERE id = $1`,
		"its window blanked": `UPDATE home_removals SET attempted_until = '' WHERE id = $1`,
		"emptied, garbled": `UPDATE home_removals SET phase = 'emptied', attempted_until = '9999-garbage' ` +
			`WHERE id = $1`,
		// AHEAD OF NOW AS TEXT AND AS TIME, so only the record's own check refuses it.
		"its window in another spelling": `UPDATE home_removals SET attempted_until = ` +
			`'2026-12-02T09:30:00.000000000+00:00' WHERE id = $1`,
		"emptied, its window in another spelling": `UPDATE home_removals SET phase = 'emptied', attempted_until = ` +
			`'2026-12-02T09:30:00.000000000+00:00' WHERE id = $1`,
	} {
		id := damaged(true, set)

		if err := a.AttemptHomeRemoval(ctx, id, HomeRemovalAdmitted, target, "run-a",
			at.Add(time.Minute)); !errors.Is(err, ErrHomeRemovalDamaged) {
			t.Errorf("a step of a removal %s answered %v; want it refused as damaged", name, err)
		}

		if err := a.ClaimHomeRemovalDeleting(ctx, id, target, "run-a", at.Add(time.Minute)); !errors.Is(err,
			ErrHomeRemovalDamaged) {
			t.Errorf("a delete's claim of a removal %s answered %v; want it refused as damaged", name, err)
		}
	}
}

// A REMOVAL IS FINISHED ONLY AT DELETING, THROUGH ITS OWN TARGET (#1465): a run that holds it at admitted or
// emptied, as a ledger restored from before its delete's claim says, or names another access point,
// finishes nothing.
func TestARemovalIsFinishedOnlyAtDeletingThroughItsTarget(t *testing.T) {
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	a, _ := newWorkspaceAllocator(t, WithClock(func() time.Time { return at }))
	ctx := t.Context()

	const target = "fsap-0123456789abcdef0"

	r, err := a.BeginHomeRemoval(ctx, 95, 1, config.HomesEFS, "efs us-west-2 fs-0123456789abcdef0", target,
		"operator")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.ClaimHomeRemovalRun(ctx, r.ID, target, "run-a", at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	if err := a.FinishHomeRemovalOfRun(ctx, r.ID, target, "run-a", "operator ana", "done"); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Errorf("a finish at admitted answered %v; want it refused", err)
	}

	if err := a.MarkHomeRemovalEmptied(ctx, r.ID, target, "run-a", "emptied"); err != nil {
		t.Fatal(err)
	}

	if err := a.FinishHomeRemovalOfRun(ctx, r.ID, target, "run-a", "operator ana", "done"); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Errorf("a finish at emptied answered %v; want it refused", err)
	}

	if err := a.ClaimHomeRemovalDeleting(ctx, r.ID, target, "run-a", at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	if err := a.FinishHomeRemovalOfRun(ctx, r.ID, "fsap-0123456789abcdef9", "run-a", "operator ana", "done"); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Errorf("a finish through another access point answered %v; want it refused", err)
	}

	if err := a.FinishHomeRemovalOfRun(ctx, r.ID, target, "run-a", "operator ana", "done"); err != nil {
		t.Fatalf("a finish at deleting through its target: %v", err)
	}
}

// EVERY MOVE OF A REMOVAL IS KEPT IN ITS TRAIL, BY WHO MOVED IT (#1465, migration 168): an owner's request
// by their GitHub user id, an operator's by name, a removal carried out and one abandoned, each once and
// in the transaction of its move; a removal of nothing is requested and carried out at once; a resume
// adds nothing; and an actor the trail could not name is refused before anything is written.
func TestEveryMoveOfARemovalIsKeptInItsTrail(t *testing.T) {
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	a, _ := newWorkspaceAllocator(t, WithClock(func() time.Time { return at }))
	ctx := t.Context()

	const (
		efsPlace   = "efs us-west-2 fs-0123456789abcdef0"
		fileSystem = "fs-0123456789abcdef0"
		target     = "fsap-0123456789abcdef0"
	)

	for name, tc := range map[string]struct {
		actor HomeRemovalActor
		says  string
	}{
		"an owner, as an operator's": {HomeRemovalActor{Owner: true, ID: 1}, "is RequestHomeRemoval's"},
		"an operator with an id":     {HomeRemovalActor{ID: 5, Name: "ana"}, "names no one who asked"},
		"an operator with no one":    {HomeRemovalActor{}, "names no one who asked"},
	} {
		if _, err := a.BeginHomeRemovalAs(ctx, 96, 1, config.HomesEFS, efsPlace, target, tc.actor); !errors.Is(err,
			ErrHomeRemovalRefused) || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("a removal asked by %s answered %v; want it refused, saying %q", name, err, tc.says)
		}
	}

	// AN OWNER BY A POSITIVE ID, never for an EFS removal of nothing, which is done as it is admitted and only an
	// operator's admission may be, and never naming no file system.
	if _, err := a.RequestHomeRemoval(ctx, 96, 0, config.HomesEFS, efsPlace, fileSystem, ""); !errors.Is(err,
		ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "by their GitHub user id alone") {
		t.Errorf("a request by owner 0 answered %v; want it refused, naming the owner's id", err)
	}

	if _, err := a.RequestHomeRemoval(ctx, 96, 1, config.HomesEFS, efsPlace, fileSystem, ""); !errors.Is(err,
		ErrNoAccessPointRecorded) {
		t.Errorf("an owner's request with no access point recorded answered %v; want ErrNoAccessPointRecorded", err)
	}

	// ANOTHER'S HOME, which RequestHomeRemoval never asks, since it asks as the owner themselves: held at the
	// admission all the same.
	if _, err := a.beginHomeRemoval(ctx, "", 96, 1, config.HomesEFS, efsPlace, "", HomeGuard{}, OwnerActor(2),
		fileSystem); !errors.Is(err, ErrHomeRemovalRefused) || !strings.Contains(err.Error(),
		"their own home's removal alone") {
		t.Errorf("owner 2 asking for owner 1's home answered %v; want it refused", err)
	}

	if _, err := a.RequestHomeRemoval(ctx, 96, 1, config.HomesEFS, efsPlace, "", ""); !errors.Is(err,
		ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "names its file system") {
		t.Errorf("an owner's EFS request naming no file system answered %v; want it refused, saying so", err)
	}

	if events, err := a.HomeRemovalEvents(ctx, 0, 0, 10); err != nil || len(events) != 0 {
		t.Fatalf("refused admissions left %+v, %v in the trail", events, err)
	}

	if err := a.RecordEFSHomeAccessPoint(ctx, fileSystem, 96, 1, EFSHomeAccessPoint{ID: target,
		ARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/" + target}); err != nil {
		t.Fatal(err)
	}

	// THE OWNER ASKS, bound to the access point recorded for them, and the operator abandons it.
	asked, err := a.RequestHomeRemoval(ctx, 96, 1, config.HomesEFS, efsPlace, fileSystem, "")
	if err != nil || asked.RequestedBy != "owner github:1" || asked.Target != target {
		t.Fatalf("an owner's request: %+v, %v; want it asked by them, bound to %s", asked, err, target)
	}

	again, err := a.RequestHomeRemoval(ctx, 96, 1, config.HomesEFS, efsPlace, fileSystem, "")
	if err != nil || again.ID != asked.ID {
		t.Fatalf("the owner asking again: %+v, %v; want the same removal", again, err)
	}

	at = at.Add(time.Minute)

	if err := a.AbandonHomeRemoval(ctx, asked.ID, "operator bo"); err != nil {
		t.Fatal(err)
	}

	// AN OPERATOR CARRIES ONE OUT, and a removal of nothing is done as it is admitted.
	at = at.Add(time.Minute)

	cephfs, err := a.BeginHomeRemoval(ctx, 96, 2, config.HomesCephFS, testPlace, "", "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.FinishHomeRemoval(ctx, cephfs.ID, " ", "removed"); !errors.Is(err, ErrHomeRemovalRefused) {
		t.Errorf("a finish naming no operator answered %v; want it refused", err)
	}

	if err := a.FinishHomeRemoval(ctx, cephfs.ID, "operator ana", "removed"); err != nil {
		t.Fatal(err)
	}

	at = at.Add(time.Minute)

	if _, err := a.BeginHomeRemoval(ctx, 96, 3, config.HomesEFS, efsPlace, "", "operator ana"); err != nil {
		t.Fatal(err)
	}

	type move struct {
		user  int64
		kind  string
		owner bool
		id    int64
		name  string
	}

	var got []move

	events, err := a.HomeRemovalEvents(ctx, 0, 0, 100)
	if err != nil {
		t.Fatal(err)
	}

	for _, e := range events {
		got = append(got, move{e.User, e.Kind, e.Actor.Owner, e.Actor.ID, e.Actor.Name})
	}

	want := []move{
		{3, HomeRemovalCarriedOut, false, 0, "operator ana"},
		{3, HomeRemovalRequested, false, 0, "operator ana"},
		{2, HomeRemovalCarriedOut, false, 0, "operator ana"},
		{2, HomeRemovalRequested, false, 0, "operator ana"},
		{1, HomeRemovalAbandonedEvent, false, 0, "operator bo"},
		{1, HomeRemovalRequested, true, 1, ""},
	}

	// IN THE ORDER OF THE MOVES, those written in one instant among them.
	if !slices.Equal(got, want) {
		t.Fatalf("the trail reads %+v; want %+v", got, want)
	}

	for i := 1; i < len(events); i++ {
		if events[i].Seq != events[i-1].Seq-1 {
			t.Errorf("the trail's sequence reads %d after %d; want each one before the last", events[i].Seq,
				events[i-1].Seq)
		}
	}

	if ofOne, err := a.HomeRemovalEvents(ctx, 96, 1, 100); err != nil || len(ofOne) != 2 ||
		ofOne[0].Kind != HomeRemovalAbandonedEvent || ofOne[1].Kind != HomeRemovalRequested {
		t.Errorf("owner 96/1's trail reads %+v, %v; want abandoned after requested", ofOne, err)
	}
}

// A HOME IS GIVEN WHERE THE LEDGER SAYS SO (#1465): an owner with nothing recorded has none, an EFS uid
// given them makes one in that organisation alone, and another owner's says nothing of theirs.
func TestAHomeIsGivenWhereTheLedgerSaysSo(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	if given, err := a.HomeGiven(ctx, 97, 1); err != nil || given {
		t.Fatalf("an owner with nothing recorded: %t, %v; want none", given, err)
	}

	if _, err := a.EFSHomeUID(ctx, 97, 1, EFSUIDRequest{Range: config.UIDRange{First: 1000000000,
		Last: 1000000010}}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		org, user int64
		want      bool
	}{{97, 1, true}, {98, 1, false}, {97, 2, false}} {
		if given, err := a.HomeGiven(ctx, tc.org, tc.user); err != nil || given != tc.want {
			t.Errorf("owner %d/%d: %t, %v; want %t", tc.org, tc.user, given, err, tc.want)
		}
	}
}

// NO WORKSPACE IS MADE UNDER ITS OWNER'S HOME'S REMOVAL (#1465): a create of theirs in that organisation is
// refused, naming the removal, while it is open, whoever asked for it, and taken again once it is carried
// out; another owner's, and theirs in another organisation, are not held by it.
func TestNoWorkspaceIsMadeUnderItsOwnersHomesRemoval(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ctx := t.Context()

	// createWorkspace's owner, 9919/583231, asks for their own home's removal.
	r, err := a.RequestHomeRemoval(ctx, 9919, 583231, config.HomesCephFS, testPlace, "", "")
	if err != nil {
		t.Fatal(err)
	}

	create := func(org, user int64, name string) error {
		_, _, err := a.CreateWorkspace(ctx, CreateRequest{Owner: "octocat", Organisation: "acme", OwnerID: user,
			OrganisationID: org, RepositoryID: 7777, Repository: "acme/test", Name: name, GoldenID: g.ID,
			CreatedBy: "test"})

		return err
	}

	if err := create(9919, 583231, "under"); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(),
		r.ID) {
		t.Fatalf("a create under the owner's removal answered %v; want it refused, naming removal %s", err, r.ID)
	}

	if live, err := a.HomeGiven(ctx, 9919, 583231); err != nil || live {
		t.Fatalf("a refused create left a workspace of the owner's (%t, %v)", live, err)
	}

	for _, o := range [][2]int64{{9919, 583232}, {9920, 583231}} {
		if err := create(o[0], o[1], fmt.Sprintf("beside-%d-%d", o[0], o[1])); err != nil {
			t.Errorf("owner %d/%d's create beside the removal answered %v; want it made", o[0], o[1], err)
		}
	}

	if err := a.FinishHomeRemoval(ctx, r.ID, "operator ana", "removed"); err != nil {
		t.Fatal(err)
	}

	if err := create(9919, 583231, "after"); err != nil {
		t.Fatalf("a create once the removal was carried out answered %v; want it made", err)
	}
}

// A WORKSPACE IS A HOME GIVEN (#1465): an owner with a workspace in an organisation, whatever its state and
// with no EFS uid, was given a home there, and their neighbours were not.
func TestAWorkspaceIsAHomeGiven(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ctx := t.Context()

	createWorkspace(t, a, g, "given") // owner 9919/583231

	for _, tc := range []struct {
		org, user int64
		want      bool
	}{{9919, 583231, true}, {9919, 583232, false}, {9920, 583231, false}} {
		if given, err := a.HomeGiven(ctx, tc.org, tc.user); err != nil || given != tc.want {
			t.Errorf("owner %d/%d: %t, %v; want %t", tc.org, tc.user, given, err, tc.want)
		}
	}
}

// AN OWNER IS ANSWERED THE OPEN REMOVAL AS IT IS (#1465): whatever access point and place an operator's
// admission bound it to, an owner asking meanwhile is answered it, never the words of an operator's resume,
// and nothing more is written.
func TestAnOwnerIsAnsweredTheOpenRemovalAsItIs(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	opened, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesEFS, "efs us-west-2 fs-0123456789abcdef0",
		"fsap-0123456789abcdef0", "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	got, err := a.RequestHomeRemoval(ctx, 41, 42, config.HomesEFS, "efs us-east-1 fs-0fedcba9876543210",
		"fs-0fedcba9876543210", "")
	if err != nil || got.ID != opened.ID || got.Target != opened.Target || got.Place != opened.Place {
		t.Fatalf("the owner asking meanwhile was answered %+v, %v; want removal %s as it is", got, err, opened.ID)
	}

	if events, err := a.HomeRemovalEvents(ctx, 41, 42, 10); err != nil || len(events) != 1 {
		t.Fatalf("the trail reads %+v, %v; want the operator's request alone", events, err)
	}
}

// A REMOVAL NAMED IS RESUMED OR NOTHING IS (#1465): ResumeHomeRemoval carries on the owner's open removal
// it names, refuses one closed or another open, and admits none in its place.
func TestARemovalNamedIsResumedOrNothingIs(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	if _, err := a.ResumeHomeRemoval(ctx, "r9", 41, 42, config.HomesCephFS, testPlace, "", "operator ana"); !errors.Is(err,
		ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "the owner has no open removal") {
		t.Fatalf("a resume with nothing open answered %v; want it refused, saying nothing is open", err)
	}

	if _, open, err := a.OpenHomeRemoval(ctx, 41, 42); err != nil || open {
		t.Fatalf("a refused resume opened a removal (%t, %v)", open, err)
	}

	r, err := a.RequestHomeRemoval(ctx, 41, 42, config.HomesCephFS, testPlace, "", "")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.ResumeHomeRemoval(ctx, "r9", 41, 42, config.HomesCephFS, testPlace, "", "operator ana"); !errors.Is(err,
		ErrHomeRemovalRefused) || !strings.Contains(err.Error(), r.ID) {
		t.Fatalf("a resume naming another while %s is open answered %v; want it refused, naming it", r.ID, err)
	}

	got, err := a.ResumeHomeRemoval(ctx, r.ID, 41, 42, config.HomesCephFS, testPlace, "", "operator ana")
	if err != nil || got.ID != r.ID || !got.Open {
		t.Fatalf("a resume of the open removal answered %+v, %v; want removal %s", got, err, r.ID)
	}

	if err := a.AbandonHomeRemoval(ctx, r.ID, "operator bo"); err != nil {
		t.Fatal(err)
	}

	if _, err := a.ResumeHomeRemoval(ctx, r.ID, 41, 42, config.HomesCephFS, testPlace, "", "operator ana"); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Fatalf("a resume of an abandoned removal answered %v; want it refused", err)
	}

	if _, open, err := a.OpenHomeRemoval(ctx, 41, 42); err != nil || open {
		t.Fatalf("a resume of an abandoned removal opened one (%t, %v)", open, err)
	}
}

// A NAME THE TRAIL CANNOT HOLD IS REFUSED BEFORE ANYTHING IS DONE (#1465): invalid UTF-8 and a NUL, which
// PostgreSQL refuses only when the move is written, are refused at the admission, the finish and the abandon.
func TestANameTheTrailCannotHoldIsRefused(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	r, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesCephFS, testPlace, "", "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"operator \xff", "operator a\x00b"} {
		if err := CheckHomeRemovalOperator(bad); !errors.Is(err, ErrHomeRemovalRefused) {
			t.Errorf("CheckHomeRemovalOperator(%q) = %v; want it refused", bad, err)
		}

		if _, err := a.BeginHomeRemoval(ctx, 43, 44, config.HomesCephFS, testPlace, "", bad); !errors.Is(err,
			ErrHomeRemovalRefused) {
			t.Errorf("an admission by %q answered %v; want it refused", bad, err)
		}

		if err := a.FinishHomeRemoval(ctx, r.ID, bad, "removed"); !errors.Is(err, ErrHomeRemovalRefused) {
			t.Errorf("a finish by %q answered %v; want it refused", bad, err)
		}

		if err := a.AbandonHomeRemoval(ctx, r.ID, bad); !errors.Is(err, ErrHomeRemovalRefused) {
			t.Errorf("an abandon by %q answered %v; want it refused", bad, err)
		}
	}

	if got, open, err := a.OpenHomeRemoval(ctx, 41, 42); err != nil || !open || got.ID != r.ID {
		t.Fatalf("the removal reads %+v, %t, %v; want it still open", got, open, err)
	}
}

// AN UNREADABLE OPEN REMOVAL IS COULD-NOT-TELL (#1465): an owner's request whose read of an open removal
// fails is answered that, never a refusal read after it, and writes nothing.
func TestAnUnreadableOpenRemovalIsCouldNotTell(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `ALTER TABLE home_removals RENAME TO home_removals_away`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	_, err := a.RequestHomeRemoval(ctx, 41, 42, config.HomesEFS, "efs us-west-2 fs-0123456789abcdef0",
		"fs-0123456789abcdef0", "")
	if err == nil || errors.Is(err, ErrHomeRemovalRefused) {
		t.Fatalf("a request whose open removal could not be read answered %v; want could-not-tell, no refusal", err)
	}

	if events, err := a.HomeRemovalEvents(ctx, 41, 42, 10); err != nil || len(events) != 0 {
		t.Fatalf("the trail reads %+v, %v; want nothing written", events, err)
	}
}

// AN OWNER'S REQUEST BINDS THE ACCESS POINT RECORDED WHERE IT IS ADMITTED (#1465): one replaced while the
// request waits for the ledger's writer is the one bound, never the one an earlier read saw.
func TestAnOwnersRequestBindsTheAccessPointRecordedWhereItIsAdmitted(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	const (
		fileSystem = "fs-0123456789abcdef0"
		first      = "fsap-0123456789abcdef1"
		replaced   = "fsap-0123456789abcdef2"
	)

	if err := a.RecordEFSHomeAccessPoint(ctx, fileSystem, 41, 42, EFSHomeAccessPoint{ID: first,
		ARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/" + first}); err != nil {
		t.Fatal(err)
	}

	type answer struct {
		r   HomeRemoval
		err error
	}

	done := make(chan answer, 1)

	// THE WRITER HELD while the request is asked and the record is replaced, until the request is proved
	// waiting for it: a read the request made outside its own transaction, before it waited, saw the first.
	waited := a.db.PoolStats().Writer.WaitCount

	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		go func() {
			r, err := a.RequestHomeRemoval(ctx, 41, 42, config.HomesEFS, "efs us-west-2 "+fileSystem, fileSystem, "")
			done <- answer{r, err}
		}()

		_, err := tx.ExecContext(ctx, `UPDATE efs_home_access_points SET access_point_id = $1, access_point_arn = $2
			WHERE file_system_id = $3 AND org_id = $4 AND user_id = $5`, replaced,
			"arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/"+replaced, fileSystem, 41, 42)
		if err != nil {
			return err
		}

		// THE REQUEST WAITS FOR THE WRITER, so whatever it read before it waited was read before this commit.
		deadline := time.Now().Add(30 * time.Second)

		for a.db.PoolStats().Writer.WaitCount == waited {
			if time.Now().After(deadline) {
				return errors.New("the request never waited for the ledger's writer")
			}

			runtime.Gosched()
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	got := <-done
	if got.err != nil || got.r.Target != replaced {
		t.Fatalf("the request bound %+v, %v; want the access point recorded when it was admitted, %s", got.r,
			got.err, replaced)
	}
}

// A MOVE AND ITS EVENT ARE ONE WRITE (#1465): with the trail unwritable, an admission leaves no removal, and a
// finish and an abandon leave theirs open; with it back, each is written with exactly one event.
func TestAMoveAndItsEventAreOneWrite(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	trail := func(away bool) {
		t.Helper()

		from, to := "home_removal_events", "home_removal_events_away"
		if !away {
			from, to = to, from
		}

		if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `ALTER TABLE `+from+` RENAME TO `+to)

			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	finished, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesCephFS, testPlace, "", "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	abandoned, err := a.BeginHomeRemoval(ctx, 43, 44, config.HomesCephFS, testPlace, "", "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	// AN EFS REMOVAL AT ITS DELETE, finished by its run.
	const target = "fsap-0123456789abcdef0"

	ran, err := a.BeginHomeRemoval(ctx, 47, 48, config.HomesEFS, "efs us-west-2 fs-0123456789abcdef0", target,
		"operator ana")
	if err == nil {
		err = a.ClaimHomeRemovalRun(ctx, ran.ID, target, "run1", time.Now().Add(time.Hour))
	}

	if err == nil {
		err = a.MarkHomeRemovalEmptied(ctx, ran.ID, target, "run1", "emptied")
	}

	if err == nil {
		err = a.ClaimHomeRemovalDeleting(ctx, ran.ID, target, "run1", time.Now().Add(time.Hour))
	}

	if err != nil {
		t.Fatal(err)
	}

	trail(true)

	if err := a.FinishHomeRemovalOfRun(ctx, ran.ID, target, "run1", "operator ana", "deleted"); err == nil {
		t.Error("a run's finish whose event could not be written was answered as done")
	}

	if _, err := a.BeginHomeRemoval(ctx, 45, 46, config.HomesCephFS, testPlace, "", "operator ana"); err == nil {
		t.Error("an admission whose event could not be written was answered as admitted")
	}

	if err := a.FinishHomeRemoval(ctx, finished.ID, "operator ana", "removed"); err == nil {
		t.Error("a finish whose event could not be written was answered as done")
	}

	if err := a.AbandonHomeRemoval(ctx, abandoned.ID, "operator bo"); err == nil {
		t.Error("an abandon whose event could not be written was answered as done")
	}

	trail(false)

	if r, open, err := a.OpenHomeRemoval(ctx, 47, 48); err != nil || !open || r.Run != "run1" ||
		r.Phase != HomeRemovalDeleting {
		t.Errorf("the EFS removal reads %+v, %t, %v; want it open, still its run's, at its delete", r, open, err)
	}

	for owner, want := range map[[2]int64]bool{{45, 46}: false, {41, 42}: true, {43, 44}: true} {
		if _, open, err := a.OpenHomeRemoval(ctx, owner[0], owner[1]); err != nil || open != want {
			t.Errorf("owner %v's removal open %t, %v; want %t, its move undone with its event", owner, open, err,
				want)
		}
	}

	if _, err := a.BeginHomeRemoval(ctx, 45, 46, config.HomesCephFS, testPlace, "", "operator ana"); err != nil {
		t.Fatal(err)
	}

	if err := a.FinishHomeRemoval(ctx, finished.ID, "operator ana", "removed"); err != nil {
		t.Fatal(err)
	}

	if err := a.AbandonHomeRemoval(ctx, abandoned.ID, "operator bo"); err != nil {
		t.Fatal(err)
	}

	if err := a.FinishHomeRemovalOfRun(ctx, ran.ID, target, "run1", "operator ana", "deleted"); err != nil {
		t.Fatal(err)
	}

	for owner, kinds := range map[[2]int64][]string{
		{47, 48}: {HomeRemovalCarriedOut, HomeRemovalRequested},
		{45, 46}: {HomeRemovalRequested},
		{41, 42}: {HomeRemovalCarriedOut, HomeRemovalRequested},
		{43, 44}: {HomeRemovalAbandonedEvent, HomeRemovalRequested},
	} {
		events, err := a.HomeRemovalEvents(ctx, owner[0], owner[1], 10)
		if err != nil {
			t.Fatal(err)
		}

		got := make([]string, 0, len(events))
		for _, e := range events {
			got = append(got, e.Kind)
		}

		if !slices.Equal(got, kinds) {
			t.Errorf("owner %v's trail reads %v; want %v, one event a move", owner, got, kinds)
		}
	}
}

// A RUN WRITES NOTHING TO A RECORD THIS LEDGER NEVER WROTE (#2274): its note, as its finish, is refused on a
// removal whose record does not read as the ledger writes it, and the detail stays as it was.
func TestARunWritesNothingToADamagedRecord(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	r, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesCephFS, testPlace, "", "operator ana")
	if err == nil {
		err = a.ClaimHomeRemovalRun(ctx, r.ID, "", "run1", time.Now().Add(time.Hour))
	}

	if err != nil {
		t.Fatal(err)
	}

	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE home_removals SET phase = 'bogus' WHERE id = $1`, r.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := a.NoteHomeRemovalOfRun(ctx, r.ID, "run1", "a word"); !errors.Is(err, ErrHomeRemovalDamaged) {
		t.Errorf("a note to a damaged record answered %v; want ErrHomeRemovalDamaged", err)
	}

	if got, _, err := a.HomeRemoval(ctx, r.ID); err != nil || got.Detail == "a word" {
		t.Errorf("the damaged record reads %+v, %v; want its detail as it was", got, err)
	}
}

// AN OPEN REMOVAL CARRYING A FINISH IS NO RECORD THIS LEDGER WROTE (#2274), nor one in no known state: each is
// damaged, and nothing is decided from it.
func TestAnOpenRemovalCarryingAFinishIsDamaged(t *testing.T) {
	for name, r := range map[string]HomeRemoval{
		"open with a finish": {ID: "r1", Open: true, Backend: config.HomesCephFS, Phase: HomeRemovalAdmitted,
			FinishedAt: "2026-12-17T09:00:00.000000000Z"},
		"asked by no one": {ID: "r1", Open: true, Backend: config.HomesCephFS, Phase: HomeRemovalAdmitted,
			RequestedBy: " "},
		"asked by invalid UTF-8": {ID: "r1", Open: true, Backend: config.HomesCephFS, Phase: HomeRemovalAdmitted,
			RequestedBy: "operator \xff"},
		"asked by a name with a NUL": {ID: "r1", Open: true, Backend: config.HomesCephFS,
			Phase: HomeRemovalAdmitted, RequestedBy: "operator a\x00b"},
		"asked by a name past its bound": {ID: "r1", Open: true, Backend: config.HomesCephFS,
			Phase: HomeRemovalAdmitted, RequestedBy: "operator " + strings.Repeat("a", MaxHomeRemovalAsker)},
		"asked at no instant the ledger writes": {ID: "r1", Open: true, Backend: config.HomesCephFS,
			Phase: HomeRemovalAdmitted, RequestedAt: "yesterday"},
		"in no known state": {ID: "r1", Backend: config.HomesCephFS, Phase: HomeRemovalAdmitted,
			FinishedAt: "2026-12-17T09:00:00.000000000Z"},
		"removed with no finish": {ID: "r1", Removed: true, Backend: config.HomesCephFS,
			Phase: HomeRemovalAdmitted},
		"abandoned with a finish not the ledger's": {ID: "r1", Abandoned: true, Backend: config.HomesCephFS,
			Phase: HomeRemovalAdmitted, FinishedAt: "yesterday"},
		"removed under a run never at its delete": {ID: "r1", Removed: true, Backend: config.HomesCephFS,
			Phase: HomeRemovalAdmitted, Run: "run1", AttemptedUntil: "2026-12-17T09:00:00.000000000Z",
			FinishedAt: "2026-12-17T09:00:00.000000000Z"},
		"abandoned under a run's claim, not an abandon's": {ID: "r1", Abandoned: true, Backend: config.HomesCephFS,
			Phase: HomeRemovalDeleting, Run: "run1", AttemptedUntil: "2026-12-17T09:02:00.000000000Z",
			FinishedAt: "2026-12-17T09:00:00.000000000Z"},
		"abandoned at its abandon's window": {ID: "r1", Abandoned: true, Backend: config.HomesCephFS,
			Phase: HomeRemovalDeleting, Run: AbandonRunPrefix + "1", AttemptedUntil: "2026-12-17T09:00:00.000000000Z",
			FinishedAt: "2026-12-17T09:00:00.000000000Z"},
		"removed under an abandon's claim": {ID: "r1", Removed: true, Backend: config.HomesCephFS,
			Phase: HomeRemovalDeleting, Run: AbandonRunPrefix + "1", AttemptedUntil: "2026-12-17T09:02:00.000000000Z",
			FinishedAt: "2026-12-17T09:00:00.000000000Z"},
		"abandoned past its abandon's window": {ID: "r1", Abandoned: true, Backend: config.HomesCephFS,
			Phase: HomeRemovalDeleting, Run: AbandonRunPrefix + "1", AttemptedUntil: "2026-12-17T09:00:00.000000000Z",
			FinishedAt: "2026-12-17T09:00:01.000000000Z"},
	} {
		if _, err := admittedAs(r).Window(); !errors.Is(err, ErrHomeRemovalDamaged) {
			t.Errorf("a removal %s reads %v; want it damaged", name, err)
		}
	}

	for name, r := range map[string]HomeRemoval{
		"open": {ID: "r1", Open: true, Backend: config.HomesCephFS, Phase: HomeRemovalAdmitted},
		"removed": {ID: "r1", Removed: true, Backend: config.HomesCephFS, Phase: HomeRemovalAdmitted,
			FinishedAt: "2026-12-17T09:00:00.000000000Z"},
		"abandoned inside its abandon's window": {ID: "r1", Abandoned: true, Backend: config.HomesCephFS,
			Phase: HomeRemovalDeleting, Run: AbandonRunPrefix + "1", AttemptedUntil: "2026-12-17T09:02:00.000000000Z",
			FinishedAt: "2026-12-17T09:00:00.000000000Z"},
	} {
		if _, err := admittedAs(r).Window(); err != nil {
			t.Errorf("a removal %s reads %v; want it as the ledger writes one", name, err)
		}
	}
}

// A CEPHFS REMOVAL IS NEVER EMPTIED (#2274): its subvolume is removed whole, so a run's claim of one moves it to
// deleting alone, and an emptying asked of it, even by the run that holds it, moves nothing.
func TestACephFSRemovalIsNeverEmptied(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	// BOUND TO AN INCARNATION, so the emptying's refusal is its backend's alone, never an empty target's.
	r, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesCephFS, testPlace, "630acf60-1373-4b66-97ea-36306f84bb09",
		"operator ana")
	if err == nil {
		err = a.ClaimHomeRemovalRun(ctx, r.ID, r.Target, "run1", time.Now().Add(time.Hour))
	}

	if err != nil {
		t.Fatal(err)
	}

	if err := a.MarkHomeRemovalEmptied(ctx, r.ID, r.Target, "run1", "emptied"); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Errorf("an emptying of a CephFS removal answered %v; want it refused", err)
	}

	if got, _, err := a.HomeRemoval(ctx, r.ID); err != nil || got.Phase != HomeRemovalAdmitted || !got.Open {
		t.Errorf("the CephFS removal reads %+v, %v; want it open and admitted", got, err)
	}
}

// NO WRITER BUT ITS RUN'S ENDS A REMOVAL A RUN HAS CLAIMED (#2274): the unguarded finish and note move only a
// removal no run has claimed, so a claimed one stays open and held by its run.
func TestNoWriterButItsRunsEndsAClaimedRemoval(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	r, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesCephFS, testPlace, "", "operator ana")
	if err == nil {
		err = a.ClaimHomeRemovalRun(ctx, r.ID, "", "run1", time.Now().Add(time.Hour))
	}

	if err != nil {
		t.Fatal(err)
	}

	if err := a.FinishHomeRemoval(ctx, r.ID, "operator bo", "removed"); err == nil {
		t.Error("an unguarded finish of a claimed removal was taken")
	}

	if err := a.NoteHomeRemoval(ctx, r.ID, "a word"); err == nil {
		t.Error("an unguarded note of a claimed removal was taken")
	}

	if got, _, err := a.HomeRemoval(ctx, r.ID); err != nil || !got.Open || got.Run != "run1" || got.Detail == "a word" {
		t.Errorf("the claimed removal reads %+v, %v; want it open, held by its run, its detail as it was", got, err)
	}
}

// A CLAIMED CEPHFS REMOVAL IS ABANDONED ONLY BY AN ABANDON'S OWN CLAIM (#2274): the unheld abandon, its run's
// window passed, refuses it and it stays open, since only a held abandon waits a step out first.
func TestAClaimedCephFSRemovalIsAbandonedOnlyByAClaim(t *testing.T) {
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	a, _ := newWorkspaceAllocator(t, WithClock(func() time.Time { return at }))
	ctx := t.Context()

	r, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesCephFS, testPlace, "", "operator ana")
	if err == nil {
		err = a.ClaimHomeRemovalRun(ctx, r.ID, "", "run1", at.Add(2*time.Minute))
	}

	if err != nil {
		t.Fatal(err)
	}

	at = at.Add(3 * time.Minute)

	if err := a.AbandonHomeRemoval(ctx, r.ID, "operator bo"); !errors.Is(err, ErrHomeRemovalRefused) ||
		!strings.Contains(err.Error(), "abandoned only by an abandon's own claim") {
		t.Errorf("an unheld abandon of a claimed CephFS removal answered %v; want it refused, saying how it is "+
			"abandoned", err)
	}

	// A RUN'S OWN MARK, copied, abandons nothing: only an abandon's own claim.
	if err := a.ClaimHomeRemovalRun(ctx, r.ID, "", "run2", at.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}

	held, _, err := a.HomeRemoval(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.AbandonHomeRemovalHeld(ctx, r.ID, "operator bo", HomeRemovalMark{Run: held.Run,
		AttemptedUntil: held.AttemptedUntil}); !errors.Is(err, ErrHomeRemovalRefused) {
		t.Errorf("a held abandon under a run's own mark answered %v; want it refused", err)
	}

	if got, _, err := a.HomeRemoval(ctx, r.ID); err != nil || !got.Open {
		t.Errorf("the claimed removal reads %+v, %v; want it open", got, err)
	}
}

// THE UNGUARDED WRITERS WRITE NOTHING TO A DAMAGED RECORD (#2274): an unclaimed removal whose record no ledger
// writes is neither finished nor noted by them.
func TestTheUnguardedWritersWriteNothingToADamagedRecord(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	r, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesCephFS, testPlace, "", "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE home_removals SET phase = 'deleting' WHERE id = $1`, r.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := a.FinishHomeRemoval(ctx, r.ID, "operator bo", "removed"); !errors.Is(err, ErrHomeRemovalDamaged) {
		t.Errorf("an unguarded finish of a damaged record answered %v; want ErrHomeRemovalDamaged", err)
	}

	if err := a.NoteHomeRemoval(ctx, r.ID, "a word"); !errors.Is(err, ErrHomeRemovalDamaged) {
		t.Errorf("an unguarded note of a damaged record answered %v; want ErrHomeRemovalDamaged", err)
	}

	if got, _, err := a.HomeRemoval(ctx, r.ID); err != nil || !got.Open || got.Detail == "a word" {
		t.Errorf("the damaged record reads %+v, %v; want it open and unwritten", got, err)
	}
}

// AN ABANDON'S CLAIM CARRIES NOTHING OUT (#2274): it neither takes a CephFS removal's delete step nor records it
// removed, even holding it at deleting.
func TestAnAbandonsClaimCarriesNothingOut(t *testing.T) {
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	a, _ := newWorkspaceAllocator(t, WithClock(func() time.Time { return at }))
	ctx := t.Context()

	// BOUND TO AN INCARNATION, so an EFS step's refusal is its backend's alone, never an empty target's.
	r, err := a.BeginHomeRemoval(ctx, 41, 42, config.HomesCephFS, testPlace, "630acf60-1373-4b66-97ea-36306f84bb09",
		"operator ana")
	if err == nil {
		err = a.ClaimHomeRemovalRun(ctx, r.ID, r.Target, "run1", at.Add(2*time.Minute))
	}

	if err == nil {
		err = a.ClaimCephFSHomeRemovalDeleting(ctx, r.ID, r.Target, "run1", at.Add(2*time.Minute))
	}

	if err != nil {
		t.Fatal(err)
	}

	// AN EFS STEP OF A CEPHFS REMOVAL, by the run that holds it, moves nothing: those steps are an EFS removal's,
	// bound to its access point.
	for name, step := range map[string]func() error{
		"delete": func() error { return a.ClaimHomeRemovalDeleting(ctx, r.ID, r.Target, "run1", at.Add(2*time.Minute)) },
		"step": func() error {
			return a.AttemptHomeRemoval(ctx, r.ID, HomeRemovalDeleting, r.Target, "run1", at.Add(2*time.Minute))
		},
	} {
		if err := step(); !errors.Is(err, ErrHomeRemovalRefused) {
			t.Errorf("an EFS %s of a CephFS removal answered %v; want it refused", name, err)
		}
	}

	at = at.Add(3 * time.Minute)
	abandon := AbandonRunPrefix + "x"

	if err := a.ClaimHomeRemovalRun(ctx, r.ID, r.Target, abandon, at.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}

	// THE RECORD AS THE ABANDON'S CLAIM LEFT IT, before anything is tried under it.
	held, _, err := a.HomeRemoval(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.ClaimCephFSHomeRemovalDeleting(ctx, r.ID, r.Target, abandon, at.Add(10*time.Minute)); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Errorf("an abandon's delete step answered %v; want it refused", err)
	}

	if err := a.FinishHomeRemovalOfRun(ctx, r.ID, r.Target, abandon, "operator bo", "removed"); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Errorf("an abandon's finish answered %v; want it refused", err)
	}

	// NOR AN EFS RUN'S STEPS, which are an EFS removal's alone, bound to its access point.
	if err := a.ClaimHomeRemovalDeleting(ctx, r.ID, r.Target, abandon, at.Add(10*time.Minute)); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Errorf("an abandon's EFS delete step answered %v; want it refused", err)
	}

	if err := a.AttemptHomeRemoval(ctx, r.ID, HomeRemovalDeleting, r.Target, abandon, at.Add(10*time.Minute)); !errors.Is(err,
		ErrHomeRemovalRefused) {
		t.Errorf("an abandon's EFS step answered %v; want it refused", err)
	}

	if got, _, err := a.HomeRemoval(ctx, r.ID); err != nil || got != held {
		t.Errorf("the removal reads %+v, %v; want it as the abandon's claim left it, %+v", got, err, held)
	}
}

// admittedAs is r as its admission wrote it: who asked and when, where r names neither.
func admittedAs(r HomeRemoval) HomeRemoval {
	if r.RequestedBy == "" {
		r.RequestedBy = "operator ana"
	}

	if r.RequestedAt == "" {
		r.RequestedAt = "2026-12-17T08:00:00.000000000Z"
	}

	return r
}

// AN ABANDON'S CLAIM TAKES NO EFS STEP (#2274): an EFS removal an abandon holds, at the phase each step would
// otherwise take, is neither emptied, nor attempted, nor claimed for its delete under the abandon's claim, and its
// record, read as the abandon left it, is unchanged.
func TestAnAbandonsClaimTakesNoEFSStep(t *testing.T) {
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	a, _ := newWorkspaceAllocator(t, WithClock(func() time.Time { return at }))
	ctx := t.Context()

	const (
		efsPlace = "efs us-west-2 fs-0123456789abcdef0"
		target   = "fsap-0123456789abcdef0"
	)

	abandon := AbandonRunPrefix + "x"

	// admitted is a removal an abandon holds at admitted; emptied one a run emptied before the abandon held it.
	stage := func(user int64, emptied bool) HomeRemoval {
		t.Helper()

		r, err := a.BeginHomeRemoval(ctx, 93, user, config.HomesEFS, efsPlace, target, "operator ana")
		if err == nil && emptied {
			err = a.ClaimHomeRemovalRun(ctx, r.ID, target, "run1", at.Add(2*time.Minute))
			if err == nil {
				err = a.MarkHomeRemovalEmptied(ctx, r.ID, target, "run1", "emptied")
			}

			at = at.Add(3 * time.Minute)
		}

		if err == nil {
			err = a.ClaimHomeRemovalRun(ctx, r.ID, target, abandon, at.Add(4*time.Minute))
		}

		if err != nil {
			t.Fatal(err)
		}

		got, _, err := a.HomeRemoval(ctx, r.ID)
		if err != nil {
			t.Fatal(err)
		}

		return got
	}

	admitted, emptied := stage(1, false), stage(2, true)
	beyond := at.Add(10 * time.Minute)

	for name, tc := range map[string]struct {
		r    HomeRemoval
		step func() error
	}{
		"emptying": {admitted, func() error { return a.MarkHomeRemovalEmptied(ctx, admitted.ID, target, abandon, "x") }},
		"attempt": {admitted, func() error {
			return a.AttemptHomeRemoval(ctx, admitted.ID, HomeRemovalAdmitted, target, abandon, beyond)
		}},
		"delete": {emptied, func() error { return a.ClaimHomeRemovalDeleting(ctx, emptied.ID, target, abandon, beyond) }},
	} {
		if err := tc.step(); !errors.Is(err, ErrHomeRemovalRefused) {
			t.Errorf("an abandon's EFS %s answered %v; want it refused", name, err)
		}

		if got, _, err := a.HomeRemoval(ctx, tc.r.ID); err != nil || got != tc.r {
			t.Errorf("after an abandon's EFS %s the removal reads %+v, %v; want it as the abandon left it, %+v", name,
				got, err, tc.r)
		}
	}
}

// A RUN EMPTIES NO RECORD THIS LEDGER NEVER WROTE (#2274): an EFS removal its run holds at admitted, its
// admission's time not one the ledger writes, is not recorded emptied.
func TestARunEmptiesNoDamagedRecord(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	const target = "fsap-0123456789abcdef0"

	r, err := a.BeginHomeRemoval(ctx, 94, 1, config.HomesEFS, "efs us-west-2 fs-0123456789abcdef0", target,
		"operator ana")
	if err == nil {
		err = a.ClaimHomeRemovalRun(ctx, r.ID, target, "run1", time.Now().Add(time.Hour))
	}

	if err == nil {
		err = a.db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE home_removals SET requested_at = 'yesterday' WHERE id = $1`, r.ID)

			return err
		})
	}

	if err != nil {
		t.Fatal(err)
	}

	if err := a.MarkHomeRemovalEmptied(ctx, r.ID, target, "run1", "emptied"); !errors.Is(err, ErrHomeRemovalDamaged) {
		t.Errorf("an emptying of a damaged record answered %v; want ErrHomeRemovalDamaged", err)
	}

	if got, _, err := a.HomeRemoval(ctx, r.ID); err != nil || got.Phase != HomeRemovalAdmitted {
		t.Errorf("the damaged record reads %+v, %v; want it admitted still", got, err)
	}
}

// A CEPHFS REMOVAL IS BOUND TO ITS HOME'S INCARNATION (#2278): admitted for one spelled as `fs subvolume info`
// spells it, or for none; resumed while the home there now is that one, or absent, and refused, changing nothing,
// while it is another, or there for a removal bound to none; and its delete claimed only for that incarnation.
func TestACephFSRemovalIsBoundToItsIncarnation(t *testing.T) {
	const (
		first = "630acf60-1373-4b66-97ea-36306f84bb09"
		since = "0f7c3d1e-8a2b-4c5d-9e6f-a1b2c3d4e5f6"
	)

	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	for _, bad := range []string{"fsap-0123456789abcdef0", "630ACF60-1373-4B66-97EA-36306F84BB09", first + "/x",
		" " + first} {
		if _, err := a.BeginHomeRemoval(ctx, 61, 1, config.HomesCephFS, testPlace, bad, "operator ana"); !errors.Is(err,
			ErrHomeRemovalRefused) {
			t.Errorf("a removal bound to %q answered %v; want it refused", bad, err)
		}
	}

	r, err := a.BeginHomeRemoval(ctx, 61, 1, config.HomesCephFS, testPlace, first, "operator ana")
	if err != nil || r.Target != first {
		t.Fatalf("a removal bound to %s: %+v, %v", first, r, err)
	}

	if _, err := r.Window(); err != nil {
		t.Fatalf("a removal bound to an incarnation reads damaged: %v", err)
	}

	// ANOTHER INCARNATION THERE NOW IS A HOME GIVEN SINCE: refused, the removal as it was.
	if _, err := a.ResumeHomeRemoval(ctx, r.ID, 61, 1, config.HomesCephFS, testPlace, since,
		"operator ana"); !errors.Is(err, ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "abandon") ||
		!strings.Contains(err.Error(), "--removal "+r.ID) {
		t.Errorf("a resume finding another incarnation answered %v; want it refused, naming the removal to read "+
			"again by", err)
	}

	for _, now := range []string{first, ""} {
		got, err := a.ResumeHomeRemoval(ctx, r.ID, 61, 1, config.HomesCephFS, testPlace, now, "operator ana")
		if err != nil || got.ID != r.ID || got.Target != first {
			t.Errorf("a resume finding %q: %+v, %v; want the removal bound to %s", now, got, err, first)
		}
	}

	// ITS DELETE, CLAIMED ONLY FOR ITS OWN INCARNATION.
	if err := a.ClaimHomeRemovalRun(ctx, r.ID, first, "run1", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	for _, other := range []string{since, ""} {
		if err := a.ClaimCephFSHomeRemovalDeleting(ctx, r.ID, other, "run1", time.Now().Add(2*time.Hour)); !errors.Is(
			err, ErrHomeRemovalRefused) {
			t.Errorf("a delete claimed for %q answered %v; want it refused", other, err)
		}
	}

	if got, _, err := a.HomeRemoval(ctx, r.ID); err != nil || got.Phase != HomeRemovalAdmitted {
		t.Errorf("after deletes claimed for other incarnations the removal reads %+v, %v; want it admitted", got, err)
	}

	if err := a.ClaimCephFSHomeRemovalDeleting(ctx, r.ID, first, "run1", time.Now().Add(2*time.Hour)); err != nil {
		t.Errorf("its own delete: %v", err)
	}

	// A REMOVAL BOUND TO NONE IS RESUMED AGAINST A HOME THERE NO MORE THAN ONE BOUND TO ANOTHER.
	legacy, err := a.BeginHomeRemoval(ctx, 61, 2, config.HomesCephFS, testPlace, "", "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.ResumeHomeRemoval(ctx, legacy.ID, 61, 2, config.HomesCephFS, testPlace, since,
		"operator ana"); !errors.Is(err, ErrHomeRemovalRefused) {
		t.Errorf("a removal bound to none, resumed against a home there, answered %v; want it refused", err)
	}

	if got, err := a.ResumeHomeRemoval(ctx, legacy.ID, 61, 2, config.HomesCephFS, testPlace, "",
		"operator ana"); err != nil || got.ID != legacy.ID {
		t.Errorf("a removal bound to none, resumed against a home absent: %+v, %v", got, err)
	}

	// AN OWNER'S REQUEST IS BOUND TO THE INCARNATION THE CONTROL PLANE READ, and only a CephFS home's names one.
	asked, err := a.RequestHomeRemoval(ctx, 61, 3, config.HomesCephFS, testPlace, "", first)
	if err != nil || asked.Target != first {
		t.Errorf("an owner's request bound to %s: %+v, %v", first, asked, err)
	}

	if _, err := a.RequestHomeRemoval(ctx, 61, 4, config.HomesEFS, "efs us-west-2 fs-0123456789abcdef0",
		"fs-0123456789abcdef0", first); !errors.Is(err, ErrHomeRemovalRefused) ||
		!strings.Contains(err.Error(), "bound where it is admitted, never by its asker") {
		t.Errorf("an EFS request naming an incarnation answered %v; want it refused as bound by its asker", err)
	}

	// THE RECORD CHECK HOLDS A CEPHFS TARGET TO AN INCARNATION'S SPELLING.
	for _, bad := range []string{"fsap-0123456789abcdef0", first + "x"} {
		damaged := HomeRemoval{ID: "r1", Open: true, Backend: config.HomesCephFS, Target: bad,
			Phase: HomeRemovalAdmitted}
		if _, err := admittedAs(damaged).Window(); !errors.Is(err, ErrHomeRemovalDamaged) {
			t.Errorf("a CephFS removal bound to %q reads %v; want it damaged", bad, err)
		}
	}
}

// A CEPHFS INCARNATION A REMOVAL CARRIED OUT IS A STALE READ, never bound again and never said to be the owner's
// last home (#2278): an EFS access point a removal deleted says the owner has been given none since; an incarnation
// says only that it was read before that removal.
func TestARemovedIncarnationIsAStaleRead(t *testing.T) {
	const first = "630acf60-1373-4b66-97ea-36306f84bb09"

	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	r, err := a.BeginHomeRemoval(ctx, 62, 1, config.HomesCephFS, testPlace, first, "operator ana")
	if err == nil {
		err = a.ClaimHomeRemovalRun(ctx, r.ID, first, "run1", time.Now().Add(time.Hour))
	}

	if err == nil {
		err = a.ClaimCephFSHomeRemovalDeleting(ctx, r.ID, first, "run1", time.Now().Add(time.Hour))
	}

	if err == nil {
		err = a.FinishHomeRemovalOfRun(ctx, r.ID, first, "run1", "operator ana", "removed")
	}

	if err != nil {
		t.Fatal(err)
	}

	for _, begin := range []func() error{
		func() error {
			_, err := a.BeginHomeRemoval(ctx, 62, 1, config.HomesCephFS, testPlace, first, "operator ana")

			return err
		},
		func() error {
			_, err := a.RequestHomeRemoval(ctx, 62, 1, config.HomesCephFS, testPlace, "", first)

			return err
		},
	} {
		if err := begin(); !errors.Is(err, ErrHomeReadStale) || errors.Is(err, ErrHomeAlreadyRemoved) ||
			errors.Is(err, ErrHomeRemovalRefused) {
			t.Errorf("a removal of an incarnation removed answered %v; want ErrHomeReadStale alone, never a refusal",
				err)
		}
	}

	// A STALE READ BEFORE ANOTHER OPEN REMOVAL'S COMPARISON: a removal of the owner's next home opened since the
	// first incarnation was read is never said to be a removal to abandon on its word.
	const since = "0f7c3d1e-8a2b-4c5d-9e6f-a1b2c3d4e5f6"

	next, err := a.BeginHomeRemoval(ctx, 62, 1, config.HomesCephFS, testPlace, since, "operator bob")
	if err != nil {
		t.Fatal(err)
	}

	_, err = a.ResumeHomeRemoval(ctx, next.ID, 62, 1, config.HomesCephFS, testPlace, first, "operator ana")
	if !errors.Is(err, ErrHomeReadStale) || strings.Contains(err.Error(), "abandon") {
		t.Errorf("a stale read resuming the next removal answered %v; want ErrHomeReadStale, never abandon", err)
	}

	if got, _, err := a.HomeRemoval(ctx, next.ID); err != nil || !got.Open || got.Target != since {
		t.Errorf("the next removal reads %+v, %v; want it open, bound to %s", got, err, since)
	}
}

// A REMOVAL BOUND TO A TARGET IS RECORDED REMOVED ONLY BY ITS RUN (#2278): the unguarded finish takes only a
// removal bound to nothing, since a target recorded removed is never bound again, and a bound one finished without
// a run's proof would refuse every later read of a home still there as stale.
func TestTheUnguardedFinishTakesNoBoundRemoval(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	r, err := a.BeginHomeRemoval(ctx, 63, 1, config.HomesCephFS, testPlace, "630acf60-1373-4b66-97ea-36306f84bb09",
		"operator ana")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.FinishHomeRemoval(ctx, r.ID, "operator ana", "removed"); !errors.Is(err, ErrHomeRemovalRefused) {
		t.Errorf("the unguarded finish of a bound removal answered %v; want it refused", err)
	}

	if got, _, err := a.HomeRemoval(ctx, r.ID); err != nil || !got.Open {
		t.Errorf("the bound removal reads %+v, %v; want it open", got, err)
	}
}
