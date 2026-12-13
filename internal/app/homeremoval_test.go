package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// removalLedgerFake records what a removal asks of the ledger.
type removalLedgerFake struct {
	calls    []string
	beginErr error
	// open is the id of a removal already open, and empty for none.
	open string
}

func (f *removalLedgerFake) BeginHomeRemoval(_ context.Context, org, user int64, backend, place, by string,
) (alloc.HomeRemoval, error) {
	f.calls = append(f.calls, "begin "+backend+" "+place+" "+by)
	if f.beginErr != nil {
		return alloc.HomeRemoval{}, f.beginErr
	}

	return alloc.HomeRemoval{ID: "r1", Org: org, User: user, Backend: backend, Place: place, RequestedBy: by,
		Open: true}, nil
}

func (f *removalLedgerFake) OpenHomeRemoval(context.Context, int64, int64) (alloc.HomeRemoval, bool, error) {
	if f.open != "" {
		return alloc.HomeRemoval{ID: f.open, Open: true}, true, nil
	}

	return alloc.HomeRemoval{}, false, nil
}

func (f *removalLedgerFake) FinishHomeRemoval(_ context.Context, id, detail string) error {
	f.calls = append(f.calls, "finish "+id+" "+detail)

	return nil
}

func (f *removalLedgerFake) NoteHomeRemoval(_ context.Context, id, detail string) error {
	f.calls = append(f.calls, "note "+id+" "+detail)

	return nil
}

// removerFake records what a removal asks of the cluster.
type removerFake struct {
	calls                   []string
	availableErr, removeErr error
	// places are what Where answers, one a call, the last again once they run out.
	places []string
}

func (f *removerFake) Where(context.Context) (string, error) {
	f.calls = append(f.calls, "where")
	if len(f.places) == 0 {
		return "cephfs fsid homes/billet", nil
	}

	p := f.places[0]
	if len(f.places) > 1 {
		f.places = f.places[1:]
	}

	return p, nil
}

func (f *removerFake) RemovalAvailable(context.Context) error {
	f.calls = append(f.calls, "available")

	return f.availableErr
}

func (f *removerFake) Remove(_ context.Context, owner agentauth.Owner) error {
	f.calls = append(f.calls, "remove "+owner.String())

	return f.removeErr
}

// A HOME IS RECORDED REMOVED ONLY ONCE THE CLUSTER PROVES IT GONE, AFTER ITS REMOVAL WAS
// ADMITTED (#1465): the cap first, which opens nothing when it is missing; the ledger's
// admission next, which removes nothing when it refuses; then the removal, recorded done on
// its proof and left open, saying why, on anything else.
func TestAHomeIsRecordedRemovedOnlyOnTheClustersProof(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	a, homes := &removalLedgerFake{}, &removerFake{}

	r, err := removeHome(ctx, a, homes, 9, 10, "operator")
	if err != nil || r.Open {
		t.Fatalf("removeHome = %+v, %v; want it done", r, err)
	}

	if !slices.Equal(homes.calls, []string{"available", "where", "remove org 9 user 10", "where"}) ||
		len(a.calls) != 2 || a.calls[0] != "begin cephfs cephfs fsid homes/billet operator" ||
		!strings.HasPrefix(a.calls[1], "finish r1 ") {
		t.Fatalf("the cluster was asked %v and the ledger %v; want the cap, the admission, the removal, then done",
			homes.calls, a.calls)
	}

	// NO CAP OPENS NOTHING.
	a, homes = &removalLedgerFake{}, &removerFake{availableErr: ceph.ErrRemovalUnavailable}
	if _, err := removeHome(ctx, a, homes, 9, 10, "operator"); !errors.Is(err, ErrHomeRemovalUnavailable) ||
		len(a.calls) != 0 {
		t.Fatalf("a missing cap answered %v and asked the ledger %v; want unavailable and nothing opened", err, a.calls)
	}

	// A PROBE THAT COULD NOT TELL IS NOT READ AS A MISSING CAP, and opens nothing either.
	a, homes = &removalLedgerFake{}, &removerFake{availableErr: errors.New("signal: killed")}
	if _, err := removeHome(ctx, a, homes, 9, 10, "operator"); err == nil || errors.Is(err,
		ErrHomeRemovalUnavailable) || len(a.calls) != 0 {
		t.Fatalf("a probe that could not tell answered %v and asked the ledger %v", err, a.calls)
	}

	// A REFUSED ADMISSION REMOVES NOTHING.
	a, homes = &removalLedgerFake{beginErr: alloc.ErrHomeRemovalRefused}, &removerFake{}
	if _, err := removeHome(ctx, a, homes, 9, 10, "operator"); !errors.Is(err, alloc.ErrHomeRemovalRefused) ||
		slices.Contains(homes.calls, "remove org 9 user 10") {
		t.Fatalf("a refused admission answered %v and asked the cluster %v; want nothing removed", err, homes.calls)
	}

	// AN OPEN REMOVAL IS NAMED WHEN THE CAP IS GONE, since starts wait on it.
	a, homes = &removalLedgerFake{open: "r0"}, &removerFake{availableErr: ceph.ErrRemovalUnavailable}
	if r, err := removeHome(ctx, a, homes, 9, 10, "operator"); !errors.Is(err, ErrHomeRemovalUnavailable) ||
		r.ID != "r0" || !strings.Contains(err.Error(), "removal r0 is open") {
		t.Fatalf("a missing cap under an open removal answered %+v, %v; want it named", r, err)
	}

	// A PROOF TAKEN WHILE THE PLACE MOVED IS NO PROOF: the removal stays open.
	a, homes = &removalLedgerFake{}, &removerFake{places: []string{"cephfs a homes/billet", "cephfs b homes/billet"}}
	if r, err := removeHome(ctx, a, homes, 9, 10, "operator"); err == nil || !r.Open ||
		!strings.HasPrefix(a.calls[len(a.calls)-1], "note r1 ") {
		t.Fatalf("a removal proved after its place moved = %+v, %v, ledger %v; want it open", r, err, a.calls)
	}

	// A REMOVAL THAT COULD NOT BE PROVED STAYS OPEN, saying why.
	a, homes = &removalLedgerFake{}, &removerFake{removeErr: errors.New("the home could not be read")}

	r, err = removeHome(ctx, a, homes, 9, 10, "operator")
	if err == nil || !r.Open || len(a.calls) != 2 || !strings.HasPrefix(a.calls[1], "note r1 ") ||
		!strings.Contains(a.calls[1], "the home could not be read") {
		t.Fatalf("an unproved removal = %+v, %v, ledger %v; want it open with its reason", r, err, a.calls)
	}
}

// AN EFS HOME, AND A DEPLOYMENT WITH NO HOMES, ARE REFUSED BEFORE ANYTHING IS OPENED.
func TestAHomeRemovalIsRefusedWhereItIsNotBuilt(t *testing.T) {
	t.Parallel()

	efs := &config.Config{Server: &config.ServerConfig{Workspaces: &config.WorkspacesConfig{
		Homes: &config.HomesConfig{Backend: config.HomesEFS}}}}

	if _, err := RemoveHome(t.Context(), efs, nil, 9, 10, "operator"); !errors.Is(err, ErrHomeRemovalUnavailable) ||
		!strings.Contains(err.Error(), "EFS") {
		t.Fatalf("an EFS home's removal answered %v; want it unavailable, saying EFS", err)
	}

	if _, err := RemoveHome(t.Context(), &config.Config{Server: &config.ServerConfig{}}, nil, 9, 10,
		"operator"); !errors.Is(err, ErrHomeRemovalUnavailable) {
		t.Fatalf("a deployment with no homes answered %v; want it unavailable", err)
	}
}
