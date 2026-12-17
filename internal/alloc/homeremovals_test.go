package alloc

import (
	"errors"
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

	if err := a.FinishHomeRemoval(ctx, r.ID, "removed"); err != nil {
		t.Fatalf("FinishHomeRemoval: %v", err)
	}

	if err := a.FinishHomeRemoval(ctx, r.ID, "removed again"); err == nil {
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

	if err := a.FinishHomeRemoval(ctx, r.ID, "removed"); err == nil {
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

// THE CONTROLLER IS HANDED EVERY OPEN REMOVAL ON ITS BACKEND, OLDEST FIRST, AND NO OTHER (#1465):
// one done, one abandoned or one on another backend is not carried out again.
func TestTheOpenRemovalsOfABackendAreListed(t *testing.T) {
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	a, _ := newWorkspaceAllocator(t, WithClock(func() time.Time { return at }))
	ctx := t.Context()

	const efsPlace = "efs us-west-2 fs-0123456789abcdef0"

	first, err := a.BeginHomeRemoval(ctx, 81, 1, config.HomesEFS, efsPlace, "fsap-0123456789abcdef0", "operator")
	if err != nil {
		t.Fatal(err)
	}

	done, err := a.BeginHomeRemoval(ctx, 81, 2, config.HomesEFS, efsPlace, "fsap-0123456789abcdef0", "operator")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.FinishHomeRemoval(ctx, done.ID, "removed"); err != nil {
		t.Fatal(err)
	}

	given, err := a.BeginHomeRemoval(ctx, 81, 3, config.HomesEFS, efsPlace, "fsap-0123456789abcdef0", "operator")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.ReserveHomeRemovalAbandon(ctx, given.ID, time.Minute); err != nil {
		t.Fatal(err)
	}

	// ITS DRAIN RUN OUT.
	at = at.Add(HomeRemovalDrain + time.Second)

	if err := a.AbandonHomeRemoval(ctx, given.ID, "operator ana"); err != nil {
		t.Fatal(err)
	}

	if _, err := a.BeginHomeRemoval(ctx, 81, 4, config.HomesCephFS, testPlace, "", "operator"); err != nil {
		t.Fatal(err)
	}

	second, err := a.BeginHomeRemoval(ctx, 81, 5, config.HomesEFS, efsPlace, "fsap-0123456789abcdef0", "operator")
	if err != nil {
		t.Fatal(err)
	}

	got, err := a.OpenHomeRemovals(ctx, config.HomesEFS, 10)
	if err != nil || len(got) != 2 || got[0].ID != first.ID || got[1].ID != second.ID || !got[0].Open {
		t.Fatalf("OpenHomeRemovals = %+v, %v; want %s then %s, open", got, err, first.ID, second.ID)
	}

	if got, err := a.OpenHomeRemovals(ctx, config.HomesEFS, 1); err != nil || len(got) != 1 || got[0].ID != first.ID {
		t.Errorf("OpenHomeRemovals at most one = %+v, %v; want the oldest", got, err)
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

	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()

		at = at.Add(d)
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

	if err := a.AttemptHomeRemoval(ctx, r.ID, HomeRemovalEmptied, target, clk().Add(time.Hour)); err == nil {
		t.Fatal("a dispatch was recorded at a phase the removal is not at")
	}

	if err := a.AttemptHomeRemoval(ctx, r.ID, HomeRemovalAdmitted, "fsap-00000000000000000",
		clk().Add(time.Hour)); err == nil {
		t.Fatal("a dispatch was recorded through another access point than the removal's")
	}

	if err := a.AttemptHomeRemoval(ctx, r.ID, HomeRemovalAdmitted, target, clk().Add(time.Hour)); err != nil {
		t.Fatalf("AttemptHomeRemoval: %v", err)
	}

	// AN EFS REMOVAL IS NEVER ABANDONED UNRESERVED: its authority comes off its access point between the
	// reservation and the abandonment, which this ledger never does itself.
	if err := a.AbandonHomeRemoval(ctx, r.ID, "operator ana"); !errors.Is(err, ErrHomeRemovalRefused) ||
		!strings.Contains(err.Error(), "comes off first") {
		t.Fatalf("an abandonment of an unreserved EFS removal answered %v; want it refused", err)
	}

	// reserveAndAbandon is an abandonment as the command makes it, its authority taken off between.
	reserveAndAbandon := func(id string) error {
		if err := a.ReserveHomeRemovalAbandon(ctx, id, time.Minute); err != nil {
			return err
		}

		// ITS DRAIN RUN OUT, and its turn at the tag with it.
		advance(HomeRemovalDrain + time.Second)

		return a.AbandonHomeRemoval(ctx, id, "operator ana")
	}

	if err := a.MarkHomeRemovalEmptied(ctx, r.ID, "fsap-00000000000000000", "emptied"); err == nil {
		t.Fatal("a home was recorded emptied through another access point than the removal's")
	}

	if err := a.MarkHomeRemovalEmptied(ctx, r.ID, target, "a node read it back empty"); err != nil {
		t.Fatalf("MarkHomeRemovalEmptied: %v", err)
	}

	if err := a.MarkHomeRemovalEmptied(ctx, r.ID, target, "again"); err == nil {
		t.Fatal("a home was recorded emptied twice")
	}

	got, err := a.HomeRemovals(ctx, 91, 1, 10)
	if err != nil || len(got) != 1 || got[0].Phase != HomeRemovalEmptied || got[0].Detail != "a node read it back empty" {
		t.Fatalf("the emptied removal reads %+v, %v", got, err)
	}

	if err := a.ClaimHomeRemovalDeleting(ctx, r.ID, "fsap-00000000000000000", clk().Add(2*time.Hour)); err == nil {
		t.Fatal("a delete was claimed through another access point than the removal's")
	}

	if err := a.ClaimHomeRemovalDeleting(ctx, r.ID, target, clk().Add(2*time.Hour)); err != nil {
		t.Fatalf("ClaimHomeRemovalDeleting: %v", err)
	}

	// CLAIMED AGAIN BEFORE EVERY DELETE, and an earlier window never moves the fence back.
	if err := a.ClaimHomeRemovalDeleting(ctx, r.ID, target, clk().Add(-time.Hour)); err != nil {
		t.Fatalf("a second claim of a delete: %v", err)
	}

	if err := reserveAndAbandon(r.ID); !errors.Is(err, ErrHomeRemovalRefused) ||
		!strings.Contains(err.Error(), "may still be being deleted") {
		t.Fatalf("an abandonment while a delete may run answered %v; want it refused, naming the delete", err)
	}

	// RESERVED, NO STEP OF IT IS CLAIMED: no delete, no dispatch and no tag, so its fence runs out.
	if err := a.ClaimHomeRemovalDeleting(ctx, r.ID, target, clk().Add(3*time.Hour)); err == nil {
		t.Error("a delete was claimed for a removal reserved for its abandonment")
	}

	if err := a.AttemptHomeRemoval(ctx, r.ID, HomeRemovalDeleting, target, clk().Add(3*time.Hour)); err == nil {
		t.Error("a dispatch was recorded for a removal reserved for its abandonment")
	}

	if err := a.AuthorizeHomeRemoval(ctx, r.ID, target, "authority", clk().Add(3*time.Hour), false); err == nil {
		t.Error("a tag was authorized for a removal reserved for its abandonment")
	}

	if got, found, err := a.HomeRemoval(ctx, r.ID); err != nil || !found || !got.Revoking() || !got.Open {
		t.Errorf("the reserved removal reads %+v (%t, %v), want it open and reserved", got, found, err)
	}

	// ITS FENCE PASSED, A REMOVAL IS ABANDONED IN ANY PHASE, and one abandoned is claimed for no delete,
	// so the controller sends none.
	for user, phase := range map[int64]string{5: HomeRemovalEmptied, 6: HomeRemovalDeleting} {
		late, err := a.BeginHomeRemoval(ctx, 91, user, config.HomesEFS, efsPlace, target, "operator")
		if err != nil {
			t.Fatal(err)
		}

		if err := a.AttemptHomeRemoval(ctx, late.ID, HomeRemovalAdmitted, target,
			clk().Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}

		if err := a.MarkHomeRemovalEmptied(ctx, late.ID, target, "emptied"); err != nil {
			t.Fatal(err)
		}

		if phase == HomeRemovalDeleting {
			if err := a.ClaimHomeRemovalDeleting(ctx, late.ID, target, clk().Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
		}

		if err := reserveAndAbandon(late.ID); err != nil {
			t.Fatalf("an abandonment of a removal %s whose fence passed: %v", phase, err)
		}

		if err := a.ClaimHomeRemovalDeleting(ctx, late.ID, target, clk().Add(time.Hour)); err == nil {
			t.Fatalf("a delete was claimed for a removal abandoned %s", phase)
		}
	}

	// A FENCE ONLY EXTENDS, and one passed lets an admitted removal be abandoned.
	other, err := a.BeginHomeRemoval(ctx, 91, 3, config.HomesEFS, efsPlace, target, "operator")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.AttemptHomeRemoval(ctx, other.ID, HomeRemovalAdmitted, target, clk().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	if err := a.AttemptHomeRemoval(ctx, other.ID, HomeRemovalAdmitted, target, clk().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	if err := reserveAndAbandon(other.ID); !errors.Is(err, ErrHomeRemovalRefused) {
		t.Fatalf("a later dispatch's earlier fence moved the fence back: abandonment answered %v", err)
	}

	passed, err := a.BeginHomeRemoval(ctx, 91, 4, config.HomesEFS, efsPlace, target, "operator")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.AttemptHomeRemoval(ctx, passed.ID, HomeRemovalAdmitted, target, clk().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	if err := reserveAndAbandon(passed.ID); err != nil {
		t.Fatalf("an abandonment once no dispatch may run answered %v", err)
	}

	if err := a.AttemptHomeRemoval(ctx, passed.ID, HomeRemovalAdmitted, target, clk()); err == nil {
		t.Fatal("a dispatch was recorded of an abandoned removal")
	}

	// A RESUME FINDING ANOTHER ACCESS POINT IS REFUSED, never bound to it.
	if _, err := a.BeginHomeRemoval(ctx, 91, 3, config.HomesEFS, efsPlace, "fsap-0123456789abcdef9",
		"operator"); !errors.Is(err, ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "bound to") {
		t.Fatalf("a resume finding another access point answered %v; want it refused", err)
	}

	// NOTHING TO REMOVE is done in the transaction that admits it.
	none, err := a.BeginHomeRemoval(ctx, 91, 5, config.HomesEFS, efsPlace, "", "operator")
	if err != nil || none.Open || !strings.Contains(none.Detail, "nothing to remove") {
		t.Fatalf("a removal of nothing reads %+v, %v; want it done", none, err)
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

// THE CONTROLLER IS HANDED THE LEAST RECENTLY ATTEMPTED REMOVAL FIRST (#1465): one whose dispatch
// keeps failing goes behind the others.
func TestTheLeastRecentlyAttemptedRemovalIsListedFirst(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ctx := t.Context()

	const efsPlace = "efs us-west-2 fs-0123456789abcdef0"

	first, err := a.BeginHomeRemoval(ctx, 92, 1, config.HomesEFS, efsPlace, "fsap-0123456789abcdef1", "operator")
	if err != nil {
		t.Fatal(err)
	}

	second, err := a.BeginHomeRemoval(ctx, 92, 2, config.HomesEFS, efsPlace, "fsap-0123456789abcdef2", "operator")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.AttemptHomeRemoval(ctx, first.ID, HomeRemovalAdmitted, first.Target,
		time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	got, err := a.OpenHomeRemovals(ctx, config.HomesEFS, 10)
	if err != nil || len(got) != 2 || got[0].ID != second.ID || got[1].ID != first.ID {
		t.Fatalf("OpenHomeRemovals = %+v, %v; want the never attempted %s first", got, err, second.ID)
	}
}

// AN EFS REMOVAL'S ABANDON DRAINS FROM ITS RESERVATION, AND ONE ABANDON AT A TIME TAKES ITS TAG (#1465):
// abandoned only HomeRemovalDrain after its first reservation, whatever its window says, so a window a
// ledger restore put back shortens nothing; its reservation's time never moves; a second abandon is
// refused while the first holds its turn; and a new removal of the same owner waits out that turn, so
// the first never takes the new one's tag off.
func TestAnEFSRemovalsAbandonDrainsFromItsReservation(t *testing.T) {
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

	if err := a.ReserveHomeRemovalAbandon(ctx, r.ID, time.Minute); err != nil {
		t.Fatal(err)
	}

	reserved, _, err := a.HomeRemoval(ctx, r.ID)
	if err != nil || reserved.RevokingAt == "" {
		t.Fatalf("the reserved removal reads %+v, %v", reserved, err)
	}

	// ITS WINDOW NEVER SET, as a ledger restored from before its dispatch says: the drain refuses.
	if err := a.AbandonHomeRemoval(ctx, r.ID, "operator ana"); !errors.Is(err, ErrHomeRemovalRefused) ||
		!strings.Contains(err.Error(), "reserved at") {
		t.Fatalf("an abandon inside its drain answered %v; want it refused, naming the reservation", err)
	}

	if err := a.ReserveHomeRemovalAbandon(ctx, r.ID, time.Minute); !errors.Is(err, ErrHomeRemovalRefused) ||
		!strings.Contains(err.Error(), "another abandon") {
		t.Fatalf("a second abandon while the first holds its turn answered %v; want it refused", err)
	}

	// ITS TURN RUN OUT, A RESERVATION AGAIN NEVER MOVES WHEN IT WAS FIRST TAKEN.
	at = at.Add(time.Minute + time.Second)

	if err := a.ReserveHomeRemovalAbandon(ctx, r.ID, time.Minute); err != nil {
		t.Fatalf("a reservation once the turn ran out: %v", err)
	}

	if again, _, err := a.HomeRemoval(ctx, r.ID); err != nil || again.RevokingAt != reserved.RevokingAt {
		t.Fatalf("the reservation moved from %s to %s (%v)", reserved.RevokingAt, again.RevokingAt, err)
	}

	at = at.Add(HomeRemovalDrain)

	if err := a.AbandonHomeRemoval(ctx, r.ID, "operator ana"); err != nil {
		t.Fatalf("an abandon past its drain: %v", err)
	}

	if err := a.ReserveHomeRemovalAbandon(ctx, r.ID, time.Minute); err == nil {
		t.Fatal("an abandoned removal was reserved again")
	}

	// THE LAST TURN STILL RUNNING: a new removal of the owner's waits it out.
	held, err := a.BeginHomeRemoval(ctx, 92, 3, config.HomesEFS, efsPlace, target, "operator")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.ReserveHomeRemovalAbandon(ctx, held.ID, 10*time.Minute); err != nil {
		t.Fatal(err)
	}

	at = at.Add(HomeRemovalDrain + time.Second)

	if err := a.AbandonHomeRemoval(ctx, held.ID, "operator ana"); err != nil {
		t.Fatal(err)
	}

	if _, err := a.BeginHomeRemoval(ctx, 92, 3, config.HomesEFS, efsPlace, target, "operator"); !errors.Is(err,
		ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "abandon") {
		t.Fatalf("a removal while the last abandon's turn may still run answered %v; want it refused", err)
	}

	at = at.Add(10 * time.Minute)

	if _, err := a.BeginHomeRemoval(ctx, 92, 3, config.HomesEFS, efsPlace, target, "operator"); err != nil {
		t.Fatalf("a removal once the last abandon's turn ran out: %v", err)
	}
}
