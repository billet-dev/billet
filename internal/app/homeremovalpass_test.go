package app

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// removalPlace is where removingHomes' homes are.
const removalPlace = "efs us-west-2 fs-0123456789abcdef0"

// The access points removals in these tests are bound to.
const (
	targetA = "fsap-0123456789abcdef1"
	targetB = "fsap-0123456789abcdef2"
)

// removingHomes is fakeHomes that carries out a removal through its target alone: each target it
// holds, the targets it was asked about and deleted, and where its homes are.
type removingHomes struct {
	*fakeHomes

	mu sync.Mutex
	// held is every target the file system holds; homeErr fails every home made ready.
	held    map[string]bool
	homeErr error
	// stillThere is how many more deletes of a target EFS still describes it after; deleteErr
	// refuses each; goneButDescribed is how many more deletes take the target and answer it still
	// described, as EFS does for a few seconds after.
	stillThere       int
	goneButDescribed int
	deleteErr        error
	readied          []string
	deleted          []string
	// tags is each target's removal tag, as its operator's command wrote it; authority overrides what a
	// target's read answers; authorityErr fails every read of it; authorityReads counts them.
	tags           map[string]string
	authority      map[string]authorityAnswer
	authorityErr   error
	authorityReads int
	// authorityAsked is target and removal of every read, as the controller asked it.
	authorityAsked []string
}

// authorityAnswer is what a target's removal tag says: its authority, and another removal's id.
type authorityAnswer struct {
	auth  workspacectl.RemovalAuthority
	other string
}

var _ workspacectl.HomeRemover = (*removingHomes)(nil)

func (r *removingHomes) RemovalAuthority(_ context.Context, target, removal string,
) (workspacectl.RemovalAuthority, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.authorityReads++
	r.authorityAsked = append(r.authorityAsked, target+" "+removal)

	if r.authorityErr != nil {
		return workspacectl.AuthorityUnknown, "", r.authorityErr
	}

	if a, set := r.authority[target]; set {
		return a.auth, a.other, nil
	}

	tag, tagged := r.tags[target]

	switch {
	case !r.held[target]:
		return workspacectl.AuthorityGone, "", nil
	case !tagged:
		return workspacectl.AuthorityMissing, "", nil
	case removal != "" && tag == removal:
		return workspacectl.AuthorityHeld, "", nil
	default:
		return workspacectl.AuthorityOther, tag, nil
	}
}

// beginAuthorized admits a removal of owner 9/user's home bound to target and authorizes it as its
// operator's command does: its authority recorded, and its target tagged with it.
func beginAuthorized(t *testing.T, a *alloc.Allocator, homes *removingHomes, user int64, target string,
) (alloc.HomeRemoval, error) {
	t.Helper()

	r, err := a.BeginHomeRemoval(t.Context(), 9, user, config.HomesEFS, removalPlace, target, "operator ana")
	if err != nil {
		return r, err
	}

	authority := fmt.Sprintf("%032x", user)

	if err := a.AuthorizeHomeRemoval(t.Context(), r.ID, target, authority, time.Time{}, false); err != nil {
		t.Fatalf("AuthorizeHomeRemoval: %v", err)
	}

	r.Authority = authority

	homes.mu.Lock()
	if homes.tags == nil {
		homes.tags = map[string]string{}
	}

	homes.tags[target] = r.AuthorityTag()
	homes.mu.Unlock()

	return r, nil
}

func (r *removingHomes) RemovalHome(_ context.Context, owner agentauth.Owner, removal, target string,
) (nodeapi.HomeDelivery, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.readied = append(r.readied, removal+" "+target)

	switch {
	case r.homeErr != nil:
		return nodeapi.HomeDelivery{}, false, r.homeErr
	case !r.held[target]:
		return nodeapi.HomeDelivery{}, true, nil
	}

	return nodeapi.HomeDelivery{Backend: config.HomesEFS, Owner: nodeapi.HomeOwner{Org: owner.Org, User: owner.User},
		EFS: &nodeapi.EFSHomeDelivery{
			FileSystem: "fs-0123456789abcdef0", Region: "us-west-2", AccessPoint: target,
			AccessPointARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/" + target,
			MountTargets:   []string{"10.2.1.10"}, UID: 1000000000, AccessKeyID: "ASIAEXAMPLEEXAMPLE12",
			SecretAccessKey: nodeapi.NewCredential("removal-secret-padding"),
			SessionToken:    nodeapi.NewCredential("removal-token-padding"),
			ExpiresAt:       time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC),
		}}, false, nil
}

func (r *removingHomes) DeleteHome(_ context.Context, target string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.deleted = append(r.deleted, target)

	switch {
	case r.deleteErr != nil:
		return false, r.deleteErr
	case r.stillThere > 0:
		r.stillThere--

		return false, nil
	}

	delete(r.held, target)

	if r.goneButDescribed > 0 {
		r.goneButDescribed--

		return false, nil
	}

	return true, nil
}

func (*removingHomes) Where() string { return removalPlace }

func (*removingHomes) FileSystem() string { return "fs-0123456789abcdef0" }

// reaches records node's current process's probe of the homes' file system, reaching it.
func reaches(t *testing.T, a *alloc.Allocator, node, incarnation string) {
	t.Helper()

	if err := a.RecordEFSHomeProbe(t.Context(), alloc.EFSHomeProbe{Node: node, Incarnation: incarnation,
		FileSystem: "fs-0123456789abcdef0", Targets: []alloc.EFSHomeProbeTarget{{
			Target: netip.MustParseAddr("10.2.1.10"), Outcome: nodeapi.ProbeReached}}}); err != nil {
		t.Fatalf("RecordEFSHomeProbe: %v", err)
	}
}

// removingController is a homes controller over removingHomes holding targetA and targetB, its node
// at the emptying's wire.
func removingController(t *testing.T) (*workspacectl.Controller, *scriptedWire,
	*removingHomes, *tokenClock, *alloc.Allocator,
) {
	t.Helper()

	clock := &tokenClock{t: time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)}
	homes := &removingHomes{fakeHomes: &fakeHomes{renew: 30 * time.Minute, clock: clock},
		held: map[string]bool{targetA: true, targetB: true}}

	// ONE CLOCK for the controller and the ledger, so a fence the controller writes is one the
	// allocator's abandonment is held to.
	ctl, a, wire, _, _ := controllerWithAllocator(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, nil,
		[]alloc.Option{alloc.WithClock(clock.now)},
		workspacectl.WithClock(clock.now), workspacectl.WithHomes(homes))

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionHomeEmpty}
	wire.homes = []string{config.HomesEFS}
	wire.mu.Unlock()

	presents(t, a, wire, "inc-1")
	reaches(t, a, ctlNode, "inc-1")

	return ctl, wire, homes, clock, a
}

// removalOf reads owner 9/user's removal id back.
func removalOf(t *testing.T, a *alloc.Allocator, user int64, id string) alloc.HomeRemoval {
	t.Helper()

	all, err := a.HomeRemovals(t.Context(), 9, user, 10)
	if err != nil {
		t.Fatal(err)
	}

	for i := range all {
		if all[i].ID == id {
			return all[i]
		}
	}

	t.Fatalf("removal %s is not recorded", id)

	return alloc.HomeRemoval{}
}

// AN EFS HOME'S REMOVAL ACTS ON ITS TARGET ALONE, AND IS DONE ONLY ON PROOF (#1465): the node is asked
// to empty the home through the access point the removal was bound to, its dispatch recorded with
// its window before it is sent; only once it answers the home emptied is the target, and no other,
// deleted and proved gone, by the next pass, and the removal recorded done; asked no more after.
func TestAnEFSHomesRemovalActsOnItsTargetAlone(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, clock, a := removingController(t)

	r, err := beginAuthorized(t, a, homes, 10, targetA)
	if err != nil {
		t.Fatal(err)
	}

	passes(t, ctl, 1)

	got := removalOf(t, a, 10, r.ID)
	if !got.Open || got.Phase != alloc.HomeRemovalEmptied || got.AttemptedUntil == "" || len(homes.deleted) != 0 {
		t.Fatalf("after the first pass the removal reads %+v after deletes %v; want it emptied, its dispatch "+
			"recorded, nothing deleted yet", got, homes.deleted)
	}

	wire.mu.Lock()
	asked := append([]nodeapi.HomeEmpty(nil), wire.emptyAsked...)
	wire.mu.Unlock()

	if len(asked) != 1 || asked[0].EFS.AccessPoint != targetA ||
		!asked[0].NotAfter.Equal(clock.now().Add(time.Minute)) {
		t.Fatalf("the node was asked %+v; want one emptying through %s, ending a minute on", asked, targetA)
	}

	if len(homes.readied) != 1 || homes.readied[0] != r.ID+" "+targetA {
		t.Errorf("the homes were made ready for %v, want %s through %s", homes.readied, r.ID, targetA)
	}

	passes(t, ctl, 1)

	got = removalOf(t, a, 10, r.ID)
	if got.Open || !strings.Contains(got.Detail, "proved gone by id") || len(homes.deleted) != 1 ||
		homes.deleted[0] != targetA {
		t.Fatalf("after the second pass the removal reads %+v after deletes %v; want it done, %s deleted", got,
			homes.deleted, targetA)
	}

	if !homes.held[targetB] {
		t.Error("another access point was deleted")
	}

	passes(t, ctl, 1)

	if n := wire.count(nodeapi.CommandHomeEmpty); n != 1 || len(homes.deleted) != 1 {
		t.Errorf("a removal done was carried out again: %d asks, deletes %v", n, homes.deleted)
	}
}

// A TARGET GONE BEFORE ITS REMOVAL EMPTIED IT IS NEVER STOOD IN FOR (#1465): the removal stays open,
// saying to abandon it, no node is asked, and nothing else is made ready or deleted. This is a
// ledger restored from before its removal finished: the owner's new home is another access point.
func TestARemovalWhoseTargetIsGoneIsNeverStoodInFor(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, clock, a := removingController(t)

	r, err := a.BeginHomeRemoval(t.Context(), 9, 10, config.HomesEFS, removalPlace, "fsap-00000000000000000",
		"operator ana")
	if err != nil {
		t.Fatal(err)
	}

	passes(t, ctl, 1)

	if got := removalOf(t, a, 10, r.ID); !got.Open || got.Phase != alloc.HomeRemovalAdmitted ||
		!strings.Contains(got.Detail, "abandon it") || wire.count(nodeapi.CommandHomeEmpty) != 0 ||
		len(homes.deleted) != 0 || got.AttemptedUntil != "" {
		t.Fatalf("a removal whose target is gone reads %+v after %d asks and deletes %v; want open, saying to "+
			"abandon it, nothing asked or deleted", got, wire.count(nodeapi.CommandHomeEmpty), homes.deleted)
	}

	// AND ABANDONED, nothing ever ran, so nothing fences it.
	if err := a.ReserveHomeRemovalAbandon(t.Context(), r.ID, time.Minute); err != nil {
		t.Fatal(err)
	}

	clock.advance(alloc.HomeRemovalDrain + time.Second)

	if err := a.AbandonHomeRemoval(t.Context(), r.ID, "operator ana"); err != nil {
		t.Errorf("abandoning a removal never dispatched: %v", err)
	}
}

// AN EMPTIED REMOVAL ONLY DELETES ITS TARGET, AND IS DONE ONLY ON PROOF (#1465): a delete EFS still
// describes is asked again; a refused delete is said; neither records it done nor asks a node again.
func TestAnEmptiedRemovalOnlyDeletesItsTarget(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, clock, a := removingController(t)

	r, err := beginAuthorized(t, a, homes, 10, targetA)
	if err != nil {
		t.Fatal(err)
	}

	homes.mu.Lock()
	homes.stillThere, homes.deleteErr = 1, nil
	homes.mu.Unlock()

	passes(t, ctl, 2)

	// ITS DELETE CLAIMED, ITS WINDOW RUN ON PAST THE DELETE: what an abandon waits out.
	window := func() string {
		return clock.now().Add(2 * time.Minute).UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
	}

	if got := removalOf(t, a, 10, r.ID); !got.Open || got.Phase != alloc.HomeRemovalDeleting ||
		!strings.Contains(got.Detail, "still describes") || got.AttemptedUntil != window() {
		t.Fatalf("a delete EFS still describes reads %+v; want open, deleting, said, its window %s", got, window())
	}

	clock.advance(time.Minute)

	homes.mu.Lock()
	homes.deleteErr = errors.New("AccessDeniedException")
	homes.mu.Unlock()

	passes(t, ctl, 1)

	// EVERY DELETE CLAIMED AGAIN RENEWS ITS WINDOW from its own pass.
	if got := removalOf(t, a, 10, r.ID); !got.Open || !strings.Contains(got.Detail, "not yet proved gone") ||
		got.AttemptedUntil != window() {
		t.Fatalf("a refused delete reads %+v; want open, said, its window renewed to %s", got, window())
	}

	clock.advance(2 * time.Minute)

	homes.mu.Lock()
	homes.deleteErr = nil
	homes.mu.Unlock()

	passes(t, ctl, 1)

	if got := removalOf(t, a, 10, r.ID); got.Open || wire.count(nodeapi.CommandHomeEmpty) != 1 {
		t.Fatalf("the removal reads %+v after %d asks; want it done, its node asked once",
			got, wire.count(nodeapi.CommandHomeEmpty))
	}
}

// A HOME NOT YET EMPTY IS NEVER DELETED, AND ANYTHING NOT TOLD LEAVES IT OPEN (#1465): a partial answer
// is said and gone on with soon after; a stuck one is said, waits its minute, and deletes nothing; a
// node that could not tell, a home not ready, a node too old and a removal admitted elsewhere each
// leave it open, saying why.
func TestAHomeNotYetEmptyIsNeverDeleted(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, clock, a := removingController(t)

	r, err := beginAuthorized(t, a, homes, 10, targetA)
	if err != nil {
		t.Fatal(err)
	}

	setEmptied := func(answer *nodeapi.HomeEmptiedAnswer, fails bool) {
		wire.mu.Lock()
		wire.emptied, wire.emptyFails = answer, fails
		wire.mu.Unlock()
	}

	setEmptied(&nodeapi.HomeEmptiedAnswer{Outcome: nodeapi.HomeEmptyPartial, Removed: 500}, false)
	passes(t, ctl, 1)

	if got := removalOf(t, a, 10, r.ID); !got.Open || got.Phase != alloc.HomeRemovalAdmitted ||
		!strings.Contains(got.Detail, "removed 500 entries") || len(homes.deleted) != 0 {
		t.Fatalf("a partial emptying reads %+v after deletes %v; want open, admitted, said", got, homes.deleted)
	}

	passes(t, ctl, 1)

	if n := wire.count(nodeapi.CommandHomeEmpty); n != 1 {
		t.Fatalf("a partial emptying was gone on with before its wait: %d asks", n)
	}

	clock.advance(20 * time.Second)
	passes(t, ctl, 1)

	if n := wire.count(nodeapi.CommandHomeEmpty); n != 2 {
		t.Fatalf("a partial emptying was not gone on with after its wait: %d asks", n)
	}

	setEmptied(&nodeapi.HomeEmptiedAnswer{Outcome: nodeapi.HomeEmptyStuck, Removed: 3}, false)
	clock.advance(20 * time.Second)
	passes(t, ctl, 1)

	if got := removalOf(t, a, 10, r.ID); !got.Open || !strings.Contains(got.Detail, "could not remove") ||
		len(homes.deleted) != 0 {
		t.Fatalf("a stuck home reads %+v after deletes %v; want open, said, nothing deleted", got, homes.deleted)
	}

	clock.advance(5 * time.Minute)
	passes(t, ctl, 1)

	if n := wire.count(nodeapi.CommandHomeEmpty); n != 3 {
		t.Fatalf("a stuck home was asked again within its hold: %d asks", n)
	}

	// INSIDE ITS HOLD, past its fence: its operator may abandon it.
	if r2, err := a.HomeRemovals(t.Context(), 9, 10, 1); err != nil || len(r2) != 1 || r2[0].AttemptedUntil == "" {
		t.Fatalf("the stuck removal reads %+v, %v", r2, err)
	}

	// A STUCK HOME WAITS LONG PAST ITS FENCE, so its operator has a window to abandon it.
	clock.advance(11 * time.Minute)
	setEmptied(nil, true)
	passes(t, ctl, 1)

	if got := removalOf(t, a, 10, r.ID); !got.Open || !strings.Contains(got.Detail, "could not tell") {
		t.Fatalf("a node that could not tell reads %+v, want open, said", got)
	}

	clock.advance(11 * time.Minute)
	setEmptied(nil, false)

	homes.mu.Lock()
	homes.homeErr = errors.New("the file system's proof failed")
	homes.mu.Unlock()

	passes(t, ctl, 1)

	if got := removalOf(t, a, 10, r.ID); !got.Open || !strings.Contains(got.Detail, "could not be proved") {
		t.Fatalf("a home not ready reads %+v, want open, said", got)
	}

	clock.advance(2 * time.Minute)

	homes.mu.Lock()
	homes.homeErr = nil
	homes.mu.Unlock()

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionHomeEmpty - 1}
	wire.mu.Unlock()

	asked := wire.count(nodeapi.CommandHomeEmpty)

	passes(t, ctl, 1)

	if got := removalOf(t, a, 10, r.ID); !got.Open || !strings.Contains(got.Detail, "wire 130") ||
		wire.count(nodeapi.CommandHomeEmpty) != asked || len(homes.deleted) != 0 {
		t.Fatalf("a node below the wire reads %+v, asked %d more times; want it never asked, said", got,
			wire.count(nodeapi.CommandHomeEmpty)-asked)
	}

	elsewhere, err := a.BeginHomeRemoval(t.Context(), 9, 11, config.HomesEFS, "efs us-east-1 fs-0aaaaaaaaaaaaaaaa",
		targetB, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	clock.advance(2 * time.Minute)
	passes(t, ctl, 2)

	if got := removalOf(t, a, 11, elsewhere.ID); !got.Open || !strings.Contains(got.Detail, "abandon it") {
		t.Fatalf("a removal admitted elsewhere reads %+v; want open, saying to abandon it", got)
	}
}
