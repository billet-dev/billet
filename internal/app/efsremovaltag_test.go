package app

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/efshome"
	"github.com/billet-dev/billet/internal/workspace"
)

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

	authority := func() (RemovalAuthority, string, error) {
		return h.RemovalAuthority(ctx, target, mine)
	}

	if auth, _, err := authority(); err != nil || auth != authorityMissing {
		t.Fatalf("an untagged access point reads %v, %v; want missing", auth, err)
	}

	if err := h.AuthorizeRemoval(ctx, target, mine); err != nil {
		t.Fatalf("AuthorizeRemoval: %v", err)
	}

	if auth, _, err := authority(); err != nil || auth != authorityHeld {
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

	if auth, _, err := authority(); err == nil || auth != authorityUnknown {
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

	if auth, _, err := authority(); err != nil || auth != authorityMissing {
		t.Fatalf("a revoked access point reads %v, %v; want missing", auth, err)
	}

	// ANOTHER REMOVAL'S TAG IS SAID AS ITSELF, AND LEFT AS IT IS by this one's revocation.
	if err := h.AuthorizeRemoval(ctx, target, theirs); err != nil {
		t.Fatal(err)
	}

	if auth, other, err := authority(); err != nil || auth != authorityOther || other != theirs {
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

	if auth, _, err := authority(); err != nil || auth != authorityGone {
		t.Errorf("a gone access point reads %v, %v; want gone", auth, err)
	}

	if err := h.RevokeRemoval(ctx, target, mineID); err != nil {
		t.Errorf("a revocation of a gone access point: %v", err)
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

	if auth, _, err := h.RemovalAuthority(ctx, target, removal); err != nil || auth != authorityHeld {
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

	if auth, _, err := h.RemovalAuthority(ctx, target, removal); err == nil || auth != authorityUnknown {
		t.Errorf("a describe with no tag list reads %v, %v; want could-not-tell", auth, err)
	}

	if err := h.RevokeRemoval(ctx, target, removal); err == nil {
		t.Error("a revocation over a describe with no tag list answered done")
	}
}
