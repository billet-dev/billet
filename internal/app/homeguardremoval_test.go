package app

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// guardedRemover is a held remover whose home reads as state, its generation and guard with its incarnation
// (#2244), and which keeps what each removal was asked with.
type guardedRemover struct {
	*heldRemover

	state ceph.HomeState

	mu       sync.Mutex
	admitted []ceph.HomeState
	removals []string
}

func (g *guardedRemover) State(context.Context, agentauth.Owner) (ceph.HomeState, error) {
	return g.state, nil
}

func (g *guardedRemover) Remove(ctx context.Context, owner agentauth.Owner, admitted ceph.HomeState, removal string,
	ready func(context.Context) (context.Context, context.CancelFunc, error),
) error {
	g.mu.Lock()
	g.admitted = append(g.admitted, admitted)
	g.removals = append(g.removals, removal)
	g.mu.Unlock()

	return g.heldRemover.Remove(ctx, owner, admitted, removal, ready)
}

const guardGeneration = "0123456789abcdef"

// A REMOVAL IS HELD TO THE GENERATION AND GUARD ITS HOME WAS READ WITH (#2244): the operator's command admits it
// bound to the state the cluster answered, records that state, and asks the cluster to remove exactly it, by its own
// id, which the cluster's mark names.
func TestARemovalIsHeldToTheGuardItsHomeWasReadWith(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	read := ceph.HomeState{Incarnation: homeFirst, Generation: guardGeneration, Guarded: true}
	homes := &guardedRemover{heldRemover: &heldRemover{}, state: read}

	got, err := removeHomeOf(ctx, f.a, agrees{}, homes, 9, 10, "operator ana", "", f.clock.now, f.sleepFor)
	if err != nil || !got.Removed {
		t.Fatalf("the removal: %+v, %v; want it done", got, err)
	}

	if want := (alloc.HomeGuard{Generation: guardGeneration, Guarded: true}); got.Guard != want {
		t.Errorf("the removal records guard %+v; want %+v, as its home was read", got.Guard, want)
	}

	if len(homes.admitted) != 1 || homes.admitted[0] != read || homes.removals[0] != got.ID {
		t.Errorf("the cluster was asked %v by %v; want exactly %+v, once, by removal %s", homes.admitted,
			homes.removals, read, got.ID)
	}
}

// A RUN THAT TAKES OVER A DELETING REMOVAL ASKS BY THAT REMOVAL'S ID (#2244), as every run does: whether a guard
// gone was a run's doing is the cluster's mark's word, never the phase the ledger says.
func TestATakeoverAsksByItsRemovalsID(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	r := f.stagedDeleting(t)
	homes := &guardedRemover{heldRemover: &heldRemover{}, state: ceph.HomeState{Incarnation: homeFirst}}

	got, err := removeHomeOf(ctx, f.a, agrees{}, homes, 9, 10, "operator ana", r.ID, f.clock.now, f.sleepFor)
	if err != nil || !got.Removed || len(homes.removals) != 1 || homes.removals[0] != r.ID {
		t.Fatalf("the takeover: %+v, %v, asked by %v; want it done, asked by %s", got, err, homes.removals, r.ID)
	}
}

// A RESUME OF A HOME GIVEN AGAIN SINCE IS REFUSED BEFORE THE CLUSTER IS ASKED (#2244): its generation moved, as a
// restored ledger's removal would find it, so the removal is left open and nothing is removed.
func TestAResumeOfAHomeGivenAgainSinceAsksNothing(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()

	r, err := f.a.BeginCephFSHomeRemoval(ctx, 9, 10, "cephfs fsid homes/billet", homeFirst,
		alloc.HomeGuard{Generation: guardGeneration, Guarded: true}, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	homes := &guardedRemover{heldRemover: &heldRemover{},
		state: ceph.HomeState{Incarnation: homeFirst, Generation: "fedcba9876543210", Guarded: true}}

	got, err := removeHomeOf(ctx, f.a, agrees{}, homes, 9, 10, "operator ana", r.ID, f.clock.now, f.sleepFor)
	if !errors.Is(err, alloc.ErrHomeRemovalRefused) || len(homes.admitted) != 0 || got.Removed {
		t.Fatalf("a resume of a home given again since: %+v, %v, asked %v; want it refused, nothing asked", got,
			err, homes.admitted)
	}

	if open, found, err := f.a.OpenHomeRemoval(ctx, 9, 10); err != nil || !found || open.ID != r.ID {
		t.Fatalf("the removal after its refused resume: %+v, %v, %v; want it open", open, found, err)
	}
}

// AN OWNER'S CEPHFS REQUEST IS BOUND TO THE GENERATION AND GUARD THE CLUSTER ANSWERED (#2244), as an operator's is.
func TestAnOwnersCephFSRequestIsBoundToItsHomesGuard(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()

	if _, err := f.a.EFSHomeUID(ctx, 9, 10, alloc.EFSUIDRequest{Range: config.UIDRange{First: 1000000000,
		Last: 1000000010}}); err != nil {
		t.Fatal(err)
	}

	read := ceph.HomeState{Incarnation: homeFirst, Generation: guardGeneration, Guarded: true}
	edge := &edgeWorkspaces{a: f.a, now: f.clock.now,
		homeTarget: func(context.Context, agentauth.Owner) (ownerHome, error) {
			return ownerHome{backend: config.HomesCephFS, place: "cephfs fsid homes/billet", ceph: read}, nil
		}}

	if _, err := edge.RequestHomeRemoval(ctx, api.WorkspaceOwner{Login: "octocat", ID: 10}, 9); err != nil {
		t.Fatalf("the owner's request: %v", err)
	}

	open, found, err := f.a.OpenHomeRemoval(ctx, 9, 10)
	if err != nil || !found || open.Target != homeFirst ||
		open.Guard != (alloc.HomeGuard{Generation: guardGeneration, Guarded: true}) {
		t.Fatalf("the owner's open removal: %+v, %v, %v; want it bound to %+v", open, found, err, read)
	}

	// A STATE THE LEDGER NEVER HOLDS (a generation of another shape) opens nothing, answered as a refusal.
	edge.homeTarget = func(context.Context, agentauth.Owner) (ownerHome, error) {
		return ownerHome{backend: config.HomesCephFS, place: "cephfs fsid homes/billet",
			ceph: ceph.HomeState{Incarnation: homeSince, Generation: "NOT-HEX", Guarded: true}}, nil
	}

	if err := f.a.AbandonHomeRemoval(ctx, open.ID, "operator ana"); err != nil {
		t.Fatal(err)
	}

	if _, err := edge.RequestHomeRemoval(ctx, api.WorkspaceOwner{Login: "octocat", ID: 10}, 9); !isRefusal(err,
		http.StatusConflict) {
		t.Fatalf("a request bound to a generation of another shape: %v; want it refused", err)
	}
}

// twiceReadyRemover asks ready twice, as ceph.Homes.Remove does (before the mark, and just before `rm`), running
// between before the second; it keeps the second's answer.
type twiceReadyRemover struct {
	*heldRemover

	between func()
	second  error
}

func (r *twiceReadyRemover) Remove(ctx context.Context, owner agentauth.Owner, admitted ceph.HomeState,
	removal string, ready func(context.Context) (context.Context, context.CancelFunc, error),
) error {
	_, done, err := ready(ctx)
	if err != nil {
		return err
	}

	done()

	r.between()

	if _, done, r.second = ready(ctx); r.second != nil {
		return r.second
	}

	done()

	return r.heldRemover.Remove(ctx, owner, admitted, removal, func(ctx context.Context) (context.Context,
		context.CancelFunc, error,
	) {
		return ctx, func() {}, nil
	})
}

// A REMOVAL WHOSE RECORD'S GUARD MOVED BETWEEN ITS TWO READIES ASKS NOTHING MORE (#2244): the second ready, just
// before `rm`, reads the record again and refuses it as one this run's admission never wrote.
func TestARemovalWhoseGuardMovedBetweenItsReadiesAsksNothingMore(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	homes := &twiceReadyRemover{heldRemover: &heldRemover{}}
	homes.between = func() {
		if err := f.db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE home_removals SET guarded = 1, generation = '0123456789abcdef'`)

			return err
		}); err != nil {
			t.Error(err)
		}
	}

	_, err := removeHomeOf(ctx, f.a, agrees{}, homes, 9, 10, "operator ana", "", f.clock.now, f.sleepFor)
	if !errors.Is(homes.second, alloc.ErrHomeRemovalDamaged) || homes.removed != 0 || err == nil {
		t.Fatalf("a removal whose guard moved between its readies: %v, the second ready %v, %d removed; want it "+
			"refused as damaged, nothing removed", err, homes.second, homes.removed)
	}
}
