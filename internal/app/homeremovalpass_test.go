package app

import (
	"context"
	"errors"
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

// removingHomes is fakeHomes that carries out a removal: the owner's home, a delete of its
// access point, and where its homes are.
type removingHomes struct {
	*fakeHomes

	mu sync.Mutex
	// never answers every owner as never given a home, homeErr every home as unready.
	never   bool
	homeErr error
	// deleted counts the deletes asked, deleteErr refuses each.
	deleted   int
	deleteErr error
	asked     []string
}

var _ workspacectl.HomeRemover = (*removingHomes)(nil)

func (r *removingHomes) RemovalHome(_ context.Context, owner agentauth.Owner, removal string) (nodeapi.HomeDelivery,
	bool, error,
) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.asked = append(r.asked, removal)

	switch {
	case r.homeErr != nil:
		return nodeapi.HomeDelivery{}, false, r.homeErr
	case r.never:
		return nodeapi.HomeDelivery{}, false, nil
	}

	return nodeapi.HomeDelivery{Backend: config.HomesEFS, Owner: nodeapi.HomeOwner{Org: owner.Org, User: owner.User},
		EFS: &nodeapi.EFSHomeDelivery{
			FileSystem: "fs-0123456789abcdef0", Region: "us-west-2", AccessPoint: "fsap-0123456789abcdef0",
			AccessPointARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/fsap-0123456789abcdef0",
			MountTargets:   []string{"10.2.1.10"}, UID: 1000000000, AccessKeyID: "ASIAEXAMPLEEXAMPLE12",
			SecretAccessKey: nodeapi.NewCredential("removal-secret-padding"),
			SessionToken:    nodeapi.NewCredential("removal-token-padding"),
			ExpiresAt:       time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC),
		}}, true, nil
}

func (r *removingHomes) DeleteHome(context.Context, agentauth.Owner) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.deleted++

	return r.deleteErr
}

func (*removingHomes) Where() string { return removalPlace }

// removingController is a homes controller over removingHomes, its node at the emptying's wire.
func removingController(t *testing.T) (*workspacectl.Controller, *scriptedWire, *removingHomes, *tokenClock,
	*alloc.Allocator,
) {
	t.Helper()

	clock := &tokenClock{t: time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)}
	homes := &removingHomes{fakeHomes: &fakeHomes{renew: 30 * time.Minute, clock: clock}}

	ctl, a, wire, _, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
		workspacectl.WithClock(clock.now), workspacectl.WithHomes(homes))

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionHomeEmpty}
	wire.homes = []string{config.HomesEFS}
	wire.mu.Unlock()

	presents(t, a, wire, "inc-1")

	return ctl, wire, homes, clock, a
}

// removalOf reads removal id back.
func removalOf(t *testing.T, a *alloc.Allocator, id string) alloc.HomeRemoval {
	t.Helper()

	all, err := a.HomeRemovals(t.Context(), 9, 10, 10)
	if err != nil {
		t.Fatal(err)
	}

	for _, r := range all {
		if r.ID == id {
			return r
		}
	}

	t.Fatalf("removal %s is not recorded", id)

	return alloc.HomeRemoval{}
}

// AN EFS HOME'S REMOVAL IS CARRIED OUT BY THE CONTROLLER, AND DONE ONLY ON PROOF (#1465): a node at
// the emptying's wire is asked to empty the owner's own home, and only once it answers it emptied
// is the access point deleted and proved gone, and the removal recorded done; asked no more after.
func TestAnEFSHomesRemovalIsDoneOnlyOnItsProof(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, _, a := removingController(t)

	r, err := a.BeginHomeRemoval(t.Context(), 9, 10, config.HomesEFS, removalPlace, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	passes(t, ctl, 1)

	got := removalOf(t, a, r.ID)
	if got.Open || !strings.Contains(got.Detail, "proved gone by id") || wire.count(nodeapi.CommandHomeEmpty) != 1 ||
		homes.deleted != 1 {
		t.Fatalf("after a pass the removal reads %+v, the node asked %d times and %d deletes; want it done once",
			got, wire.count(nodeapi.CommandHomeEmpty), homes.deleted)
	}

	if len(homes.asked) != 1 || homes.asked[0] != r.ID {
		t.Errorf("the owner's home was made ready for %v, want the removal %s", homes.asked, r.ID)
	}

	passes(t, ctl, 1)

	if n := wire.count(nodeapi.CommandHomeEmpty); n != 1 {
		t.Errorf("a removal done was carried out again: %d asks", n)
	}
}

// A HOME NOT YET EMPTY IS GONE ON WITH, AND NOTHING IS DELETED BEFORE IT IS (#1465): a partial
// answer is said and asked again the next pass; a stuck one is said, waits a minute, and deletes
// nothing; a node that could not tell, a delete refused, a node too old, and a home not ready
// each leave the removal open, saying why.
func TestAHomeNotYetEmptyIsNeverDeleted(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, clock, a := removingController(t)

	r, err := a.BeginHomeRemoval(t.Context(), 9, 10, config.HomesEFS, removalPlace, "operator ana")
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

	if got := removalOf(t, a, r.ID); !got.Open || !strings.Contains(got.Detail, "removed 500 entries") ||
		homes.deleted != 0 {
		t.Fatalf("a partial emptying reads %+v after %d deletes, want open, said, nothing deleted", got, homes.deleted)
	}

	passes(t, ctl, 1)

	if n := wire.count(nodeapi.CommandHomeEmpty); n != 2 {
		t.Fatalf("a partial emptying was not gone on with the next pass: %d asks", n)
	}

	setEmptied(&nodeapi.HomeEmptiedAnswer{Outcome: nodeapi.HomeEmptyStuck, Removed: 3}, false)
	passes(t, ctl, 1)

	if got := removalOf(t, a, r.ID); !got.Open || !strings.Contains(got.Detail, "could not remove") ||
		homes.deleted != 0 {
		t.Fatalf("a stuck home reads %+v after %d deletes, want open, said, nothing deleted", got, homes.deleted)
	}

	passes(t, ctl, 1)

	if n := wire.count(nodeapi.CommandHomeEmpty); n != 3 {
		t.Fatalf("a stuck home was asked again within its minute: %d asks", n)
	}

	clock.advance(2 * time.Minute)
	setEmptied(nil, true)
	passes(t, ctl, 1)

	if got := removalOf(t, a, r.ID); !got.Open || !strings.Contains(got.Detail, "could not tell") {
		t.Fatalf("a node that could not tell reads %+v, want open, said", got)
	}

	clock.advance(2 * time.Minute)
	setEmptied(nil, false)

	homes.mu.Lock()
	homes.deleteErr = errors.New("still described")
	homes.mu.Unlock()

	passes(t, ctl, 1)

	if got := removalOf(t, a, r.ID); !got.Open || !strings.Contains(got.Detail, "not yet proved gone") ||
		homes.deleted != 1 {
		t.Fatalf("a delete not proved reads %+v after %d deletes, want open, said", got, homes.deleted)
	}

	clock.advance(2 * time.Minute)

	homes.mu.Lock()
	homes.deleteErr, homes.homeErr = nil, errors.New("the file system's proof failed")
	homes.mu.Unlock()

	passes(t, ctl, 1)

	if got := removalOf(t, a, r.ID); !got.Open || !strings.Contains(got.Detail, "could not be made ready") {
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

	if got := removalOf(t, a, r.ID); !got.Open || !strings.Contains(got.Detail, "wire 130") ||
		wire.count(nodeapi.CommandHomeEmpty) != asked {
		t.Fatalf("a node below the wire reads %+v, asked %d times; want it never asked, said", got,
			wire.count(nodeapi.CommandHomeEmpty)-asked)
	}
}

// AN OWNER NEVER GIVEN A HOME HAS NOTHING TO REMOVE, AND A REMOVAL ADMITTED ELSEWHERE IS CARRIED
// OUT NOWHERE HERE (#1465): the first is done with no node asked; the second stays open, saying to
// abandon it.
func TestARemovalWithNothingHereIsNeverEmptied(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, _, a := removingController(t)

	homes.mu.Lock()
	homes.never = true
	homes.mu.Unlock()

	r, err := a.BeginHomeRemoval(t.Context(), 9, 10, config.HomesEFS, removalPlace, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	passes(t, ctl, 1)

	if got := removalOf(t, a, r.ID); got.Open || !strings.Contains(got.Detail, "never given a home") ||
		wire.count(nodeapi.CommandHomeEmpty) != 0 || homes.deleted != 0 {
		t.Fatalf("an owner never given a home reads %+v; want done, no node asked, nothing deleted", got)
	}

	elsewhere, err := a.BeginHomeRemoval(t.Context(), 9, 10, config.HomesEFS, "efs us-east-1 fs-0aaaaaaaaaaaaaaaa",
		"operator ana")
	if err != nil {
		t.Fatal(err)
	}

	passes(t, ctl, 1)

	if got := removalOf(t, a, elsewhere.ID); !got.Open || !strings.Contains(got.Detail, "abandon it") ||
		wire.count(nodeapi.CommandHomeEmpty) != 0 {
		t.Fatalf("a removal admitted elsewhere reads %+v; want open, saying to abandon it", got)
	}
}
