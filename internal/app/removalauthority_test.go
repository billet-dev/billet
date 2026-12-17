package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/efshome"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// A REMOVAL WHOSE ACCESS POINT DOES NOT CARRY ITS AUTHORITY DOES NOTHING (#1465): its operator's command
// tags the access point with its id and its abandon takes the tag off first, so a row restored from a
// ledger put back from before its authority ended finds the tag missing, or another removal's; and an
// access point that could not be read authorizes nothing either. Each holds the row open, saying why,
// with no node asked and nothing deleted, whether the home was emptied yet or not; once the tag is
// back, it goes on.
func TestARemovalItsAccessPointDoesNotAuthorizeDoesNothing(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		set  func(*removingHomes)
		says string
	}{
		"its tag missing": {
			set: func(h *removingHomes) {
				h.authority = map[string]authorityAnswer{targetA: {auth: workspacectl.AuthorityMissing}}
			},
			says: "carries no removal's authority",
		},
		"another removal's id": {
			set: func(h *removingHomes) {
				h.authority = map[string]authorityAnswer{targetA: {auth: workspacectl.AuthorityOther,
					other: strings.Repeat("e", 32)}}
			},
			says: "carries removal " + strings.Repeat("e", 32) + "'s authority",
		},
		"a describe that could not tell": {
			set:  func(h *removingHomes) { h.authorityErr = errors.New("ThrottlingException") },
			says: "could not be told",
		},
	}

	for name, c := range cases {
		for _, emptied := range []bool{false, true} {
			t.Run(name+map[bool]string{false: ", admitted", true: ", emptied"}[emptied], func(t *testing.T) {
				t.Parallel()

				ctl, wire, homes, clock, a := removingController(t)

				r, err := beginAuthorized(t, a, homes, 10, targetA)
				if err != nil {
					t.Fatal(err)
				}

				if emptied {
					if err := a.MarkHomeRemovalEmptied(t.Context(), r.ID, targetA, "emptied"); err != nil {
						t.Fatal(err)
					}
				}

				homes.mu.Lock()
				c.set(homes)
				homes.mu.Unlock()

				passes(t, ctl, 1)

				got := removalOf(t, a, 10, r.ID)
				if !got.Open || !strings.Contains(got.Detail, c.says) {
					t.Errorf("the removal reads %+v, want it open, saying %q", got, c.says)
				}

				// ASKED OF THIS REMOVAL'S OWN TARGET AND ID, never another's.
				homes.mu.Lock()
				asked := slices.Clone(homes.authorityAsked)
				homes.mu.Unlock()

				if len(asked) == 0 || asked[0] != targetA+" "+r.AuthorityTag() {
					t.Errorf("the controller asked the authority of %v, want %s for %s", asked, targetA,
						r.AuthorityTag())
				}

				homes.mu.Lock()
				reads, deleted := homes.authorityReads, slices.Clone(homes.deleted)
				homes.mu.Unlock()

				if n := wire.count(nodeapi.CommandHomeEmpty); n != 0 || len(deleted) != 0 || reads == 0 {
					t.Errorf("an unauthorized removal asked %d emptyings and deleted %v after %d reads", n, deleted,
						reads)
				}

				// THE TAG BACK, past the hold: it goes on.
				homes.mu.Lock()
				homes.authority, homes.authorityErr = nil, nil
				homes.mu.Unlock()

				clock.advance(11 * time.Minute)
				passes(t, ctl, 1)

				if emptied {
					if got := removalOf(t, a, 10, r.ID); got.Open {
						t.Errorf("an authorized emptied removal reads %+v, want it done", got)
					}
				} else if wire.count(nodeapi.CommandHomeEmpty) != 1 {
					t.Error("an authorized removal asked no node to empty its home")
				}
			})
		}
	}
}

// AN ACCESS POINT'S REMOVAL TAG IS READ, WRITTEN AND TAKEN OFF AS THE ONE AUTHORITY (#1465): held, missing,
// another's and gone each said as itself, a describe that failed never as missing; an authorization
// tags and reads back; a revocation takes off only this removal's tag, leaves another's, and is done
// where the access point is gone.
func TestAnAccessPointsRemovalTagIsReadWrittenAndTakenOff(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)
	ctx := t.Context()

	given, err := h.Home(ctx, ownedWorkspace(7, 8), workspace.Compute{})
	if err != nil {
		t.Fatal(err)
	}

	target := given.EFS.AccessPoint
	mineID := strings.Repeat("a", 32)
	mine, theirs := mineID+"."+strings.Repeat("1", 32), strings.Repeat("b", 32)+"."+strings.Repeat("2", 32)

	authority := func() (workspacectl.RemovalAuthority, string, error) {
		return h.RemovalAuthority(ctx, target, mine)
	}

	if auth, _, err := authority(); err != nil || auth != workspacectl.AuthorityMissing {
		t.Fatalf("an untagged access point reads %v, %v; want missing", auth, err)
	}

	if err := h.AuthorizeRemoval(ctx, target, mine); err != nil {
		t.Fatalf("AuthorizeRemoval: %v", err)
	}

	if auth, _, err := authority(); err != nil || auth != workspacectl.AuthorityHeld {
		t.Fatalf("an access point tagged with the removal reads %v, %v; want held", auth, err)
	}

	efs.mu.Lock()
	tag := efs.points[target].Tags[efshome.TagRemoval]
	efs.mu.Unlock()

	if tag != mine {
		t.Fatalf("the access point is tagged %s=%q, want %q", efshome.TagRemoval, tag, mine)
	}

	// A DESCRIBE THAT FAILED IS COULD-NOT-TELL, never missing.
	left := 0

	efs.mu.Lock()
	efs.describesLeft = &left
	efs.mu.Unlock()

	if auth, _, err := authority(); err == nil || auth != workspacectl.AuthorityUnknown {
		t.Errorf("a describe that failed reads %v, %v; want could-not-tell", auth, err)
	}

	if err := h.RevokeRemoval(ctx, target, mineID); err == nil {
		t.Error("a revocation that could not read the access point answered done")
	}

	efs.mu.Lock()
	efs.describesLeft = nil
	efs.mu.Unlock()

	// A TAG THAT FAILED IS NO AUTHORIZATION.
	efs.mu.Lock()
	efs.tagFails = true
	efs.mu.Unlock()

	if err := h.AuthorizeRemoval(ctx, target, theirs); err == nil {
		t.Error("a tag EFS refused answered authorized")
	}

	efs.mu.Lock()
	efs.tagFails = false
	efs.mu.Unlock()

	if err := h.RevokeRemoval(ctx, target, mineID); err != nil {
		t.Fatalf("RevokeRemoval: %v", err)
	}

	if auth, _, err := authority(); err != nil || auth != workspacectl.AuthorityMissing {
		t.Fatalf("a revoked access point reads %v, %v; want missing", auth, err)
	}

	// ANOTHER REMOVAL'S TAG IS SAID AS ITSELF, AND LEFT AS IT IS by this one's revocation.
	if err := h.AuthorizeRemoval(ctx, target, theirs); err != nil {
		t.Fatal(err)
	}

	if auth, other, err := authority(); err != nil || auth != workspacectl.AuthorityOther || other != theirs {
		t.Fatalf("an access point tagged with another removal reads %v %q, %v; want another's, %s", auth, other,
			err, theirs)
	}

	efs.mu.Lock()
	writes := efs.tagWrites
	efs.mu.Unlock()

	if err := h.RevokeRemoval(ctx, target, mineID); err != nil {
		t.Fatalf("RevokeRemoval over another's tag: %v", err)
	}

	efs.mu.Lock()
	tag, after := efs.points[target].Tags[efshome.TagRemoval], efs.tagWrites
	efs.mu.Unlock()

	if tag != theirs || after != writes {
		t.Errorf("a revocation over another removal's tag left %q after %d writes, want %q untouched", tag,
			after-writes, theirs)
	}

	// GONE BY ITS ID: said gone, and revoked.
	efs.mu.Lock()
	delete(efs.points, target)
	efs.mu.Unlock()

	if auth, _, err := authority(); err != nil || auth != workspacectl.AuthorityGone {
		t.Errorf("a gone access point reads %v, %v; want gone", auth, err)
	}

	if err := h.RevokeRemoval(ctx, target, mineID); err != nil {
		t.Errorf("a revocation of a gone access point: %v", err)
	}
}

// AN EFS REMOVAL IS ADMITTED WITH ITS AUTHORITY ON ITS ACCESS POINT (#1465): bound to its target and that
// target tagged with its id, a tag that failed answered as one with the row left open for the command
// run again, and nothing tagged for a removal of nothing.
func TestAnEFSRemovalIsAdmittedWithItsAuthorityOnItsAccessPoint(t *testing.T) {
	t.Parallel()

	a := newHomesAllocator(t)
	ctx := t.Context()

	probedAt(t, a, "current", nodeapi.VersionHomeEmpty)

	homes := &admitTargets{target: targetA}

	r, err := removeEFSHome(ctx, a, homes, 9, 10, "operator ana")
	if err != nil || !r.Open || len(homes.authorized) != 1 ||
		!strings.HasPrefix(homes.authorized[0], targetA+" "+r.ID+".") {
		t.Fatalf("removeEFSHome = %+v, %v after authorizing %v; want it open and %s tagged with its authority", r,
			err, homes.authorized, targetA)
	}

	// THE AUTHORITY RECORDED IS THE ONE TAGGED.
	if got := removalOf(t, a, 10, r.ID); got.Authority == "" ||
		homes.authorized[0] != targetA+" "+got.AuthorityTag() {
		t.Errorf("the removal records authority %q and its target was tagged %v", got.Authority, homes.authorized)
	}

	failing := &admitTargets{target: targetA, authorizeErr: errors.New("ThrottlingException")}

	again, err := removeEFSHome(ctx, a, failing, 9, 11, "operator ana")
	if err == nil || !again.Open || !strings.Contains(err.Error(), "run the command again") {
		t.Fatalf("an admission whose tag failed = %+v, %v; want it open, saying to run it again", again, err)
	}

	nothing := &admitTargets{}

	if none, err := removeEFSHome(ctx, a, nothing, 9, 12, "operator ana"); err != nil || none.Open ||
		len(nothing.authorized) != 0 {
		t.Fatalf("a removal of nothing = %+v, %v after authorizing %v; want it done, nothing tagged", none, err,
			nothing.authorized)
	}
}

// revoker is the homes an abandon takes a removal's authority off through, and what it asked.
type revoker struct {
	place   string
	err     error
	revoked []string
	// reservedAtRevoke says the removal was reserved, and still open, when its authority came off.
	reservedAtRevoke []bool
	a                *alloc.Allocator
}

func (r *revoker) Where() string { return r.place }

func (r *revoker) RevokeRemoval(ctx context.Context, target, removal string) error {
	r.revoked = append(r.revoked, target+" "+removal)

	got, found, err := r.a.HomeRemoval(ctx, removal)
	r.reservedAtRevoke = append(r.reservedAtRevoke, err == nil && found && got.Open && got.Revoking())

	return r.err
}

// AN EFS REMOVAL'S ABANDON IS RESERVED FIRST, AND TAKES ITS AUTHORITY OFF ONLY ONCE NOTHING OF IT MAY STILL
// RUN (#1465): reserved, and refused while a step may still run, the reservation kept, after which no
// dispatch, delete or tag of it is claimed; refused, the row open, where the tag could not be taken
// off; and otherwise untagged while reserved and open, then abandoned. One whose file system this
// control plane no longer reaches is refused until its operator says its tag came off by hand. A
// AN EFS REMOVAL'S ABANDON IS RESERVED FIRST, AND TAKES ITS AUTHORITY OFF ONLY ONCE NOTHING OF IT MAY STILL
// RUN (#1465): reserved, and refused while a step may still run, the reservation kept, after which no
// dispatch, delete or tag of it is claimed; refused, the row open, where the tag could not be taken
// off; refused while another abandon holds its turn; and otherwise untagged while reserved and open,
// then abandoned. Its drain counts from its reservation, never from a window. One whose file system
// this control plane no longer reaches is refused until its operator says its tag came off by hand. A
// removal read by its id is reached however many others are open.
func TestAnEFSRemovalsAbandonIsReservedAndTakesItsAuthorityOffFirst(t *testing.T) {
	t.Parallel()

	// ONE CLOCK for the ledger and the abandon, so the fence each reads is the same.
	clock := &tokenClock{t: time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)}
	_, a, _, _, _ := controllerWithAllocator(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, nil,
		[]alloc.Option{alloc.WithClock(clock.now)})
	ctx := t.Context()

	r, err := a.BeginHomeRemoval(ctx, 9, 10, config.HomesEFS, removalPlace, targetA, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	// A DISPATCH WHOSE WINDOW RUNS AN HOUR ON.
	if err := a.AttemptHomeRemoval(ctx, r.ID, alloc.HomeRemovalAdmitted, targetA, clock.now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	homes := &revoker{place: removalPlace, a: a}

	if err := abandonHomeRemoval(ctx, a, homes, r.ID, "operator ana", false, clock.now()); !errors.Is(err,
		alloc.ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "reserved") || len(homes.revoked) != 0 {
		t.Fatalf("an abandon while a dispatch may run: %v after revoking %v; want it refused, reserved, nothing "+
			"revoked", err, homes.revoked)
	}

	// RESERVED, KEPT: nothing of it is claimed again, so the window runs out.
	if err := a.AttemptHomeRemoval(ctx, r.ID, alloc.HomeRemovalAdmitted, targetA, clock.now().Add(2*time.Hour)); err == nil {
		t.Error("a dispatch was recorded for a removal its abandon reserved")
	}

	if err := a.AuthorizeHomeRemoval(ctx, r.ID, targetA, "authority", clock.now().Add(2*time.Hour), false); err == nil {
		t.Error("a tag was authorized for a removal its abandon reserved")
	}

	// THE WINDOW RUN OUT, AND THE FIRST ABANDON'S TURN.
	clock.advance(61 * time.Minute)
	homes.err = errors.New("ThrottlingException")

	if err := abandonHomeRemoval(ctx, a, homes, r.ID, "operator ana", false, clock.now()); err == nil {
		t.Fatal("an abandon whose untag failed succeeded")
	}

	if got := removalOf(t, a, 10, r.ID); !got.Open {
		t.Fatalf("an abandon whose untag failed left the removal %+v, want it open", got)
	}

	// ITS TURN STILL RUNNING: another abandon waits it out.
	homes.err, homes.revoked, homes.reservedAtRevoke = nil, nil, nil

	if err := abandonHomeRemoval(ctx, a, homes, r.ID, "operator ana", false, clock.now()); !errors.Is(err,
		alloc.ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "another abandon") || len(homes.revoked) != 0 {
		t.Fatalf("an abandon inside another's turn: %v after revoking %v; want it refused", err, homes.revoked)
	}

	clock.advance(removalRevokeTurn + time.Second)

	if err := abandonHomeRemoval(ctx, a, homes, r.ID, "operator ana", false, clock.now()); err != nil {
		t.Fatalf("an abandon past the window: %v", err)
	}

	if !slices.Equal(homes.revoked, []string{targetA + " " + r.ID}) || !slices.Equal(homes.reservedAtRevoke,
		[]bool{true}) {
		t.Errorf("the abandon revoked %v while reserved %v; want %s's authority taken off once reserved",
			homes.revoked, homes.reservedAtRevoke, targetA)
	}

	if got := removalOf(t, a, 10, r.ID); got.Open || !got.Abandoned {
		t.Errorf("the removal reads %+v, want it abandoned", got)
	}

	// ITS DRAIN COUNTS FROM ITS RESERVATION: a removal never dispatched, as a ledger restored from before
	// its dispatch says, still waits it out.
	drained, err := a.BeginHomeRemoval(ctx, 9, 30, config.HomesEFS, removalPlace, targetA, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	if err := abandonHomeRemoval(ctx, a, homes, drained.ID, "operator ana", false, clock.now()); !errors.Is(err,
		alloc.ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("an abandon inside its drain: %v; want it refused", err)
	}

	clock.advance(alloc.HomeRemovalDrain + time.Second)

	if err := abandonHomeRemoval(ctx, a, homes, drained.ID, "operator ana", false, clock.now()); err != nil {
		t.Fatalf("an abandon past its drain: %v", err)
	}

	// ELSEWHERE: refused until its operator says the tag came off by hand.
	other, err := a.BeginHomeRemoval(ctx, 9, 20, config.HomesEFS, "efs us-east-1 fs-0123456789abcdef9", targetA,
		"operator ana")
	if err != nil {
		t.Fatal(err)
	}

	homes.revoked = nil

	if err := abandonHomeRemoval(ctx, a, homes, other.ID, "operator ana", false, clock.now()); !errors.Is(err,
		alloc.ErrHomeRemovalRefused) {
		t.Fatalf("an abandon of a removal elsewhere inside its drain: %v", err)
	}

	clock.advance(alloc.HomeRemovalDrain + time.Second)

	if err := abandonHomeRemoval(ctx, a, homes, other.ID, "operator ana", false, clock.now()); !errors.Is(err,
		ErrRemovalTagLeft) || !strings.Contains(err.Error(), "untag-resource") || len(homes.revoked) != 0 {
		t.Fatalf("an abandon of a removal elsewhere: %v after revoking %v; want it refused, saying how", err,
			homes.revoked)
	}

	if got := removalOf(t, a, 20, other.ID); !got.Open {
		t.Fatalf("a refused abandon of a removal elsewhere left it %+v, want it open", got)
	}

	clock.advance(removalRevokeTurn + time.Second)

	if err := abandonHomeRemoval(ctx, a, homes, other.ID, "operator ana", true, clock.now()); err != nil {
		t.Fatalf("an abandon of a removal elsewhere, untagged by hand: %v", err)
	}

	if got := removalOf(t, a, 20, other.ID); got.Open || len(homes.revoked) != 0 {
		t.Errorf("the removal elsewhere reads %+v after revoking %v, want it abandoned, nothing revoked here", got,
			homes.revoked)
	}

	// A REMOVAL NOT RECORDED is refused, never abandoned unrevoked.
	if err := abandonHomeRemoval(ctx, a, homes, strings.Repeat("f", 32), "operator ana", false,
		clock.now()); err == nil {
		t.Error("an abandon of a removal not recorded answered nil")
	}
}

// A LAPSED AUTHORITY BEGINS AGAIN, AND A RESERVED REMOVAL IS NEVER AUTHORIZED (#1465): a removal restored
// emptied, its tag gone with the abandon a restore rolled back, is reset to admitted when its command
// is run again, so its home is emptied again before its access point is deleted; one whose access
// point still carries its authority keeps its phase; and one reserved for its abandonment is refused,
// nothing tagged.
func TestALapsedAuthorityBeginsAgainAndAReservedOneIsNeverAuthorized(t *testing.T) {
	t.Parallel()

	a := newHomesAllocator(t)
	ctx := t.Context()

	probedAt(t, a, "current", nodeapi.VersionHomeEmpty)

	r, err := a.BeginHomeRemoval(ctx, 9, 10, config.HomesEFS, removalPlace, targetA, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.MarkHomeRemovalEmptied(ctx, r.ID, targetA, "emptied before the backup"); err != nil {
		t.Fatal(err)
	}

	homes := &admitTargets{target: targetA}

	again, err := removeEFSHome(ctx, a, homes, 9, 10, "operator ana")
	if err != nil || again.ID != r.ID {
		t.Fatalf("the command run again = %+v, %v; want removal %s resumed", again, err, r.ID)
	}

	if got := removalOf(t, a, 10, r.ID); got.Phase != alloc.HomeRemovalAdmitted || got.AttemptedUntil == "" {
		t.Errorf("a removal whose authority had lapsed reads %+v, want it admitted again, its tag fenced", got)
	}

	// ITS AUTHORITY HELD, A RESUME KEEPS ITS PHASE.
	if err := a.MarkHomeRemovalEmptied(ctx, r.ID, targetA, "emptied again"); err != nil {
		t.Fatal(err)
	}

	if _, err := removeEFSHome(ctx, a, homes, 9, 10, "operator ana"); err != nil {
		t.Fatal(err)
	}

	if got := removalOf(t, a, 10, r.ID); got.Phase != alloc.HomeRemovalEmptied {
		t.Errorf("a removal whose access point carries its authority reads %+v, want it emptied still", got)
	}

	if err := a.ReserveHomeRemovalAbandon(ctx, r.ID, time.Minute); err != nil {
		t.Fatal(err)
	}

	reserved := &admitTargets{target: targetA}

	if _, err := removeEFSHome(ctx, a, reserved, 9, 10, "operator ana"); err == nil || len(reserved.authorized) != 0 {
		t.Errorf("a removal reserved for its abandonment was authorized: %v after tagging %v", err,
			reserved.authorized)
	}
}

// A TAG WHOSE ANSWER WAS LOST, OR WHOSE READ BACK FAILED, IS NEVER SAID NOT WRITTEN, AND A DESCRIBE WITH NO
// TAG LIST IS COULD-NOT-TELL (#1465): EFS took the tag and its answer was lost, so the authorization
// fails saying it may be carried out, and the access point carries it; a read back that failed fails
// the authorization; and an answer with no tag list reads neither held nor missing, and revokes
// nothing.
func TestATagsAmbiguityIsNeverReadAsNoTag(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)
	ctx := t.Context()

	given, err := h.Home(ctx, ownedWorkspace(7, 8), workspace.Compute{})
	if err != nil {
		t.Fatal(err)
	}

	target := given.EFS.AccessPoint
	removal := strings.Repeat("a", 32)

	efs.mu.Lock()
	efs.tagLost = true
	efs.mu.Unlock()

	if err := h.AuthorizeRemoval(ctx, target, removal); err == nil {
		t.Fatal("a tag whose answer was lost answered authorized")
	}

	efs.mu.Lock()
	efs.tagLost = false
	efs.mu.Unlock()

	if auth, _, err := h.RemovalAuthority(ctx, target, removal); err != nil || auth != workspacectl.AuthorityHeld {
		t.Fatalf("an access point a lost answer tagged reads %v, %v; want held, the tag EFS took", auth, err)
	}

	// A READ BACK THAT FAILED.
	one := 0

	efs.mu.Lock()
	efs.describesLeft = &one
	efs.mu.Unlock()

	if err := h.AuthorizeRemoval(ctx, target, removal); err == nil {
		t.Error("a tag whose read back failed answered authorized")
	}

	efs.mu.Lock()
	efs.describesLeft = nil
	efs.noTagList = true
	efs.mu.Unlock()

	if auth, _, err := h.RemovalAuthority(ctx, target, removal); err == nil || auth != workspacectl.AuthorityUnknown {
		t.Errorf("a describe with no tag list reads %v, %v; want could-not-tell", auth, err)
	}

	if err := h.RevokeRemoval(ctx, target, removal); err == nil {
		t.Error("a revocation over a describe with no tag list answered done")
	}
}

// A REMOVAL WHOSE ACCESS POINT IS GONE IS NEVER STEPPED, AND IS DONE ONLY ON ITS OWN DELETE (#1465):
// admitted, it is held, saying so, no node asked; emptied, it is held too, since a ledger put back
// from before its abandon says emptied of a home that may hold files again, unless this process
// deleted the access point itself, when the read that proves it gone finishes it, no delete sent
// again.
func TestARemovalWhoseAccessPointIsGoneIsNeverStepped(t *testing.T) {
	t.Parallel()

	for _, emptied := range []bool{false, true} {
		t.Run(map[bool]string{false: "admitted", true: "emptied"}[emptied], func(t *testing.T) {
			t.Parallel()

			ctl, wire, homes, _, a := removingController(t)

			r, err := beginAuthorized(t, a, homes, 10, targetA)
			if err != nil {
				t.Fatal(err)
			}

			if emptied {
				if err := a.MarkHomeRemovalEmptied(t.Context(), r.ID, targetA, "emptied"); err != nil {
					t.Fatal(err)
				}
			}

			homes.mu.Lock()
			delete(homes.held, targetA)
			homes.mu.Unlock()

			passes(t, ctl, 1)

			got := removalOf(t, a, 10, r.ID)

			homes.mu.Lock()
			deleted, readied := slices.Clone(homes.deleted), slices.Clone(homes.readied)
			homes.mu.Unlock()

			switch {
			case wire.count(nodeapi.CommandHomeEmpty) != 0 || len(deleted) != 0 || len(readied) != 0:
				t.Errorf("a removal whose access point is gone asked %d emptyings, readied %v and deleted %v",
					wire.count(nodeapi.CommandHomeEmpty), readied, deleted)
			case !got.Open || !strings.Contains(got.Detail, "is gone"):
				t.Errorf("a removal whose access point is gone, which this process did not delete, reads %+v; "+
					"want it held, saying so", got)
			}
		})
	}

	t.Run("deleted by this process", func(t *testing.T) {
		t.Parallel()

		ctl, _, homes, clock, a := removingController(t)

		r, err := beginAuthorized(t, a, homes, 10, targetA)
		if err != nil {
			t.Fatal(err)
		}

		if err := a.MarkHomeRemovalEmptied(t.Context(), r.ID, targetA, "emptied"); err != nil {
			t.Fatal(err)
		}

		// EFS TOOK THE DELETE AND STILL DESCRIBES IT ONCE, as it does for a few seconds.
		homes.mu.Lock()
		homes.goneButDescribed = 1
		homes.mu.Unlock()

		passes(t, ctl, 1)

		if got := removalOf(t, a, 10, r.ID); !got.Open {
			t.Fatalf("a delete EFS still describes reads %+v, want it open", got)
		}

		clock.advance(time.Minute)
		passes(t, ctl, 1)

		homes.mu.Lock()
		deletes := len(homes.deleted)
		homes.mu.Unlock()

		if got := removalOf(t, a, 10, r.ID); got.Open || !strings.Contains(got.Detail, "proved gone by id") ||
			deletes != 1 {
			t.Errorf("a removal whose own delete took its access point reads %+v after %d deletes; want it done, "+
				"one delete sent", got, deletes)
		}
	})
}

// REMOVALS HELD FOR THEIR OWN REASON NEVER KEEP ANOTHER FROM ITS TURN (#1465): the least recently stepped
// goes next, so one whose access point carries its authority is carried forward though others ahead of
// it in the ledger's order are held.
func TestHeldRemovalsNeverKeepAnotherFromItsTurn(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, clock, a := removingController(t)

	var held []string

	for user := int64(11); user <= 13; user++ {
		r, err := beginAuthorized(t, a, homes, user, targetB)
		if err != nil {
			t.Fatal(err)
		}

		held = append(held, r.ID)

		// ADMITTED IN ORDER, so the ledger lists the held ones first.
		clock.advance(time.Second)
	}

	r, err := beginAuthorized(t, a, homes, 10, targetA)
	if err != nil {
		t.Fatal(err)
	}

	homes.mu.Lock()
	homes.authority = map[string]authorityAnswer{targetB: {auth: workspacectl.AuthorityMissing}}
	homes.mu.Unlock()

	// EACH HELD ONE'S HOLD RUNS OUT AT EVERY PASS, the worst case for whoever comes after them.
	for range 6 {
		// THE NODE PROBES AS IT DOES LIVE, so the clock moving on never makes it stale.
		reaches(t, a, ctlNode, "inc-1")
		passes(t, ctl, 1)
		clock.advance(11 * time.Minute)
	}

	if wire.count(nodeapi.CommandHomeEmpty) == 0 {
		t.Errorf("removal %s, authorized, was never carried forward behind %v, held", r.ID, held)
	}
}

// A NODE THAT CAN EMPTY A HOME IS REACHED HOWEVER MANY BEFORE IT KEEP FAILING (#1465): each dispatch goes
// to the next node after the one last tried, round all of them, so two that never answer never keep
// the third from its turn.
func TestANodeThatCanEmptyAHomeIsReachedHoweverManyFailBeforeIt(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, clock, a := removingController(t)

	// TWO NODES BEFORE THE ONE THAT WORKS, in name order: they fail; ws-node answers.
	failing := []string{"node-a", "node-b"}

	for _, node := range failing {
		if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
			Name: node, Provider: config.ProviderFirecracker, VCPU: 16, Memory: 64 * config.GiB,
			WireMin: nodeapi.MinVersion, WireMax: alloc.WorkspaceWireVersion, WireVersion: alloc.WorkspaceWireVersion,
			RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: ctlStore, SuspendsWorkspaces: true,
			Incarnation: "inc-1",
		}); err != nil {
			t.Fatal(err)
		}
	}

	wire.mu.Lock()
	wire.others = failing
	wire.emptyFailsOn = map[string]bool{"node-a": true, "node-b": true}
	wire.mu.Unlock()

	r, err := beginAuthorized(t, a, homes, 10, targetA)
	if err != nil {
		t.Fatal(err)
	}

	for range 4 {
		for _, node := range append([]string{ctlNode}, failing...) {
			reaches(t, a, node, "inc-1")
		}

		passes(t, ctl, 1)
		clock.advance(11 * time.Minute)
	}

	wire.mu.Lock()
	to := slices.Clone(wire.to)
	wire.mu.Unlock()

	if !slices.Contains(to, ctlNode) {
		t.Errorf("the emptying went to %v, never %s, the one node that answers", to, ctlNode)
	}

	if got := removalOf(t, a, 10, r.ID); got.Phase == alloc.HomeRemovalAdmitted {
		t.Errorf("the removal reads %+v, want its home emptied by %s", got, ctlNode)
	}
}

// A TAG IS SENT ONLY BEFORE ITS DEADLINE, AND ITS WINDOW OUTLASTS THAT DEADLINE (#1465): both are taken
// from one instant, the window recorded past the deadline before anything is sent, so an abandon that
// waits the window out never meets a tag landing after it; a tag whose deadline passed before it was
// sent is never sent, and nothing lands.
func TestATagIsSentOnlyBeforeItsDeadline(t *testing.T) {
	t.Parallel()

	a := newHomesAllocator(t)
	ctx := t.Context()

	r, err := a.BeginHomeRemoval(ctx, 9, 10, config.HomesEFS, removalPlace, targetA, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	// THE INSTANT TAKEN, then the process held up past the tag's deadline before it is sent.
	late := time.Now().Add(-removalTagBound - time.Second)
	homes := &admitTargets{target: targetA}

	if err := authorizeRemoval(ctx, a, homes, r, func() time.Time { return late }); err == nil {
		t.Fatal("a tag sent past its deadline answered authorized")
	}

	if len(homes.tags) != 0 {
		t.Errorf("a tag past its deadline landed: %v", homes.tags)
	}

	got := removalOf(t, a, 10, r.ID)

	until, err := time.Parse(time.RFC3339Nano, got.AttemptedUntil)
	if err != nil || until.Before(late.Add(removalTagBound+time.Minute)) {
		t.Errorf("the window recorded is %q (%v), want it at least a minute past the tag's deadline %s",
			got.AttemptedUntil, err, late.Add(removalTagBound))
	}
}

// ONLY A LAPSE READ AS ONE BEGINS A REMOVAL AGAIN (#1465): an authority that could not be read, or an
// access point gone, changes nothing of it and tags nothing, so a delete settling is never sent back
// to an emptying it cannot finish.
func TestOnlyALapseReadAsOneBeginsARemovalAgain(t *testing.T) {
	t.Parallel()

	a := newHomesAllocator(t)
	ctx := t.Context()

	r, err := a.BeginHomeRemoval(ctx, 9, 10, config.HomesEFS, removalPlace, targetA, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.MarkHomeRemovalEmptied(ctx, r.ID, targetA, "emptied"); err != nil {
		t.Fatal(err)
	}

	for name, homes := range map[string]*admitTargets{
		"a read that could not tell": {target: targetA, authorityErr: errors.New("ThrottlingException")},
		"an access point gone":       {target: targetA, gone: true},
	} {
		if err := authorizeRemoval(ctx, a, homes, r, time.Now); err == nil {
			t.Errorf("%s: authorized", name)
		}

		if got := removalOf(t, a, 10, r.ID); got.Phase != alloc.HomeRemovalEmptied || got.Authority != "" ||
			len(homes.authorized) != 0 {
			t.Errorf("%s: the removal reads %+v after tagging %v; want it emptied still, nothing authorized",
				name, got, homes.authorized)
		}
	}
}
