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

				r, err := a.BeginHomeRemoval(t.Context(), 9, 10, config.HomesEFS, removalPlace, targetA, "operator ana")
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
	mine, theirs := strings.Repeat("a", 32), strings.Repeat("b", 32)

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

	if err := h.RevokeRemoval(ctx, target, mine); err == nil {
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

	if err := h.RevokeRemoval(ctx, target, mine); err != nil {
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

	if err := h.RevokeRemoval(ctx, target, mine); err != nil {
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

	if err := h.RevokeRemoval(ctx, target, mine); err != nil {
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
	if err != nil || !r.Open || !slices.Equal(homes.authorized, []string{targetA + " " + r.ID}) {
		t.Fatalf("removeEFSHome = %+v, %v after authorizing %v; want it open and %s tagged with its id", r, err,
			homes.authorized, targetA)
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
	// openAtRevoke says the removal was still open in the ledger when its authority came off.
	openAtRevoke []bool
	a            *alloc.Allocator
}

func (r *revoker) Where() string { return r.place }

func (r *revoker) RevokeRemoval(ctx context.Context, target, removal string) error {
	r.revoked = append(r.revoked, target+" "+removal)

	got, err := r.a.HomeRemovals(ctx, 9, 10, 10)
	r.openAtRevoke = append(r.openAtRevoke, err == nil && len(got) == 1 && got[0].Open)

	return r.err
}

// AN EFS REMOVAL'S ABANDON TAKES ITS AUTHORITY OFF FIRST, AND ONLY ONCE NOTHING OF IT MAY STILL RUN (#1465):
// refused, its tag left, while a dispatch may still run; refused, the row left open, where the tag
// could not be taken off; and otherwise untagged while the row is still open, then abandoned. One whose
// file system this control plane no longer reaches is abandoned with its tag left, which is said.
func TestAnEFSRemovalsAbandonTakesItsAuthorityOffFirst(t *testing.T) {
	t.Parallel()

	a := newHomesAllocator(t)
	ctx := t.Context()

	r, err := a.BeginHomeRemoval(ctx, 9, 10, config.HomesEFS, removalPlace, targetA, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	// THE LEDGER'S CLOCK IS REAL TIME: the dispatch's window has passed for it, and an abandon reading the
	// time as before the window ends is refused.
	fence := time.Now().Add(-time.Hour)

	if err := a.AttemptHomeRemoval(ctx, r.ID, alloc.HomeRemovalAdmitted, targetA, fence); err != nil {
		t.Fatal(err)
	}

	homes := &revoker{place: removalPlace, a: a}

	if err := abandonHomeRemoval(ctx, a, homes, r.ID, "operator ana", fence.Add(-time.Minute)); !errors.Is(err,
		alloc.ErrHomeRemovalRefused) || len(homes.revoked) != 0 {
		t.Fatalf("an abandon while a dispatch may run: %v after revoking %v; want refused, nothing revoked", err,
			homes.revoked)
	}

	later := time.Now()
	homes.err = errors.New("ThrottlingException")

	if err := abandonHomeRemoval(ctx, a, homes, r.ID, "operator ana", later); err == nil {
		t.Fatal("an abandon whose untag failed succeeded")
	}

	if got := removalOf(t, a, 10, r.ID); !got.Open {
		t.Fatalf("an abandon whose untag failed left the removal %+v, want it open", got)
	}

	homes.err, homes.revoked, homes.openAtRevoke = nil, nil, nil

	if err := abandonHomeRemoval(ctx, a, homes, r.ID, "operator ana", later); err != nil {
		t.Fatalf("an abandon past the window: %v", err)
	}

	if !slices.Equal(homes.revoked, []string{targetA + " " + r.ID}) || !slices.Equal(homes.openAtRevoke,
		[]bool{true}) {
		t.Errorf("the abandon revoked %v while open %v; want %s's authority taken off first", homes.revoked,
			homes.openAtRevoke, targetA)
	}

	if got := removalOf(t, a, 10, r.ID); got.Open || !got.Abandoned {
		t.Errorf("the removal reads %+v, want it abandoned", got)
	}

	// ELSEWHERE: abandoned, its tag left, said.
	other, err := a.BeginHomeRemoval(ctx, 9, 20, config.HomesEFS, "efs us-east-1 fs-0123456789abcdef9", targetA,
		"operator ana")
	if err != nil {
		t.Fatal(err)
	}

	homes.revoked = nil

	if err := abandonHomeRemoval(ctx, a, homes, other.ID, "operator ana", later); !errors.Is(err, ErrRemovalTagLeft) ||
		len(homes.revoked) != 0 {
		t.Fatalf("an abandon of a removal elsewhere: %v after revoking %v; want it abandoned, its tag left, said",
			err, homes.revoked)
	}

	if got := removalOf(t, a, 20, other.ID); got.Open {
		t.Errorf("the removal elsewhere reads %+v, want it abandoned", got)
	}
}
