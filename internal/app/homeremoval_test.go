package app

import (
	"context"
	"errors"
	"fmt"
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
	// open is the id of a removal already open, and empty for none; openErr fails its read.
	open    string
	openErr error
}

func (f *removalLedgerFake) BeginHomeRemoval(_ context.Context, org, user int64, backend, place, _, by string,
) (alloc.HomeRemoval, error) {
	f.calls = append(f.calls, "begin "+backend+" "+place+" "+by)
	if f.beginErr != nil {
		return alloc.HomeRemoval{}, f.beginErr
	}

	return alloc.HomeRemoval{ID: "r1", Org: org, User: user, Backend: backend, Place: place, RequestedBy: by,
		Open: true}, nil
}

func (f *removalLedgerFake) ResumeHomeRemoval(_ context.Context, id string, org, user int64, backend, place, _,
	by string,
) (alloc.HomeRemoval, error) {
	f.calls = append(f.calls, "resume "+id+" "+backend+" "+place+" "+by)
	if f.beginErr != nil {
		return alloc.HomeRemoval{}, f.beginErr
	}

	// AN OWNER'S REQUEST, resumed by the operator who carries it out.
	return alloc.HomeRemoval{ID: id, Org: org, User: user, Backend: backend, Place: place,
		RequestedBy: alloc.OwnerActor(user).String(), Open: true}, nil
}

func (f *removalLedgerFake) OpenHomeRemoval(context.Context, int64, int64) (alloc.HomeRemoval, bool, error) {
	if f.openErr != nil {
		return alloc.HomeRemoval{}, false, f.openErr
	}

	if f.open != "" {
		return alloc.HomeRemoval{ID: f.open, Open: true}, true, nil
	}

	return alloc.HomeRemoval{}, false, nil
}

func (f *removalLedgerFake) FinishHomeRemoval(_ context.Context, id, by, detail string) error {
	f.calls = append(f.calls, "finish "+id+" by "+by+": "+detail)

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

	r, err := removeHomeOf(ctx, a, homes, 9, 10, "operator", "")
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
	if _, err := removeHomeOf(ctx, a, homes, 9, 10, "operator", ""); !errors.Is(err, ErrHomeRemovalUnavailable) ||
		len(a.calls) != 0 {
		t.Fatalf("a missing cap answered %v and asked the ledger %v; want unavailable and nothing opened", err, a.calls)
	}

	// A PROBE THAT COULD NOT TELL IS NOT READ AS A MISSING CAP, and opens nothing either.
	a, homes = &removalLedgerFake{}, &removerFake{availableErr: errors.New("signal: killed")}
	if _, err := removeHomeOf(ctx, a, homes, 9, 10, "operator", ""); err == nil || errors.Is(err,
		ErrHomeRemovalUnavailable) || len(a.calls) != 0 {
		t.Fatalf("a probe that could not tell answered %v and asked the ledger %v", err, a.calls)
	}

	// A REFUSED ADMISSION REMOVES NOTHING.
	a, homes = &removalLedgerFake{beginErr: alloc.ErrHomeRemovalRefused}, &removerFake{}
	if _, err := removeHomeOf(ctx, a, homes, 9, 10, "operator", ""); !errors.Is(err, alloc.ErrHomeRemovalRefused) ||
		slices.Contains(homes.calls, "remove org 9 user 10") {
		t.Fatalf("a refused admission answered %v and asked the cluster %v; want nothing removed", err, homes.calls)
	}

	// AN OPEN REMOVAL IS NAMED WHEN THE CAP IS GONE, since starts wait on it.
	a, homes = &removalLedgerFake{open: "r0"}, &removerFake{availableErr: ceph.ErrRemovalUnavailable}
	if r, err := removeHomeOf(ctx, a, homes, 9, 10, "operator", ""); !errors.Is(err, ErrHomeRemovalUnavailable) ||
		r.ID != "r0" || !strings.Contains(err.Error(), "removal r0 is open") {
		t.Fatalf("a missing cap under an open removal answered %+v, %v; want it named", r, err)
	}

	// A PROOF TAKEN WHILE THE PLACE MOVED IS NO PROOF: the removal stays open.
	a, homes = &removalLedgerFake{}, &removerFake{places: []string{"cephfs a homes/billet", "cephfs b homes/billet"}}
	if r, err := removeHomeOf(ctx, a, homes, 9, 10, "operator", ""); err == nil || !r.Open ||
		!strings.HasPrefix(a.calls[len(a.calls)-1], "note r1 ") {
		t.Fatalf("a removal proved after its place moved = %+v, %v, ledger %v; want it open", r, err, a.calls)
	}

	// A REMOVAL THAT COULD NOT BE PROVED STAYS OPEN, saying why.
	a, homes = &removalLedgerFake{}, &removerFake{removeErr: errors.New("the home could not be read")}

	r, err = removeHomeOf(ctx, a, homes, 9, 10, "operator", "")
	if err == nil || !r.Open || len(a.calls) != 2 || !strings.HasPrefix(a.calls[1], "note r1 ") ||
		!strings.Contains(a.calls[1], "the home could not be read") {
		t.Fatalf("an unproved removal = %+v, %v, ledger %v; want it open with its reason", r, err, a.calls)
	}
}

// A DEPLOYMENT WITH NO HOMES IS REFUSED BEFORE ANYTHING IS OPENED.
func TestAHomeRemovalIsRefusedWhereThereAreNoHomes(t *testing.T) {
	t.Parallel()

	if _, err := RemoveHome(t.Context(), &config.Config{Server: &config.ServerConfig{}}, nil, 9, 10,
		"operator"); !errors.Is(err, ErrHomeRemovalUnavailable) {
		t.Fatalf("a deployment with no homes answered %v; want it unavailable", err)
	}
}

// A CEPHFS REMOVAL NAMED IS RESUMED, NEVER ADMITTED (#1465): the ledger is asked for that removal alone, and
// one it refuses removes nothing.
func TestACephFSRemovalNamedIsResumedNeverAdmitted(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	a, homes := &removalLedgerFake{}, &removerFake{}

	r, err := removeHomeOf(ctx, a, homes, 9, 10, "operator ana", "r9")
	if err != nil || r.ID != "r9" || r.Open || len(a.calls) != 2 ||
		a.calls[0] != "resume r9 cephfs cephfs fsid homes/billet operator ana" ||
		!strings.HasPrefix(a.calls[1], "finish r9 by operator ana: ") {
		t.Fatalf("removeHomeOf = %+v, %v, the ledger asked %v; want the owner's removal r9 resumed and finished by "+
			"operator ana", r, err, a.calls)
	}

	// NO ONE THE TRAIL CAN NAME: refused before the cluster is asked anything.
	a, homes = &removalLedgerFake{}, &removerFake{}

	if _, err := removeHomeOf(ctx, a, homes, 9, 10, " ", ""); !errors.Is(err, alloc.ErrHomeRemovalRefused) ||
		len(homes.calls) != 0 || len(a.calls) != 0 {
		t.Fatalf("a removal by no one: %v, the cluster asked %v, the ledger %v; want it refused, nothing asked", err,
			homes.calls, a.calls)
	}

	// THE CAP MISSING: the one named, never another, is what is said, and a read that failed is said as that.
	for name, tc := range map[string]struct {
		ledger *removalLedgerFake
		says   string
		unread bool
	}{
		"another open": {&removalLedgerFake{open: "r2"}, "the owner's open removal is r2", false},
		"none open":    {&removalLedgerFake{}, "the owner has no open removal", false},
		"the read that fails": {&removalLedgerFake{openErr: errors.New("the ledger is away")}, "whether removal r9 is open could not be read",
			true},
	} {
		homes = &removerFake{availableErr: ceph.ErrRemovalUnavailable}

		_, err := removeHomeOf(ctx, tc.ledger, homes, 9, 10, "operator ana", "r9")
		if err == nil || !strings.Contains(err.Error(), tc.says) || errors.Is(err, alloc.ErrHomeRemovalRefused) ==
			tc.unread || slices.Contains(homes.calls, "remove org 9 user 10") {
			t.Errorf("%s, no cap, r9 named: %v; want it saying %q, refused %t, nothing removed", name, err, tc.says,
				!tc.unread)
		}
	}

	// NONE NAMED, THE LEDGER UNREAD: said as that, never as no removal open.
	a, homes = &removalLedgerFake{openErr: errors.New("the ledger is away")},
		&removerFake{availableErr: ceph.ErrRemovalUnavailable}

	if _, err := removeHomeOf(ctx, a, homes, 9, 10, "operator ana", ""); err == nil ||
		!strings.Contains(err.Error(), "whether a removal of the owner's home is open could not be read") {
		t.Fatalf("no cap and the ledger unread: %v; want it saying the open removal could not be read", err)
	}

	// A NAME THE TRAIL CANNOT HOLD: refused before the cluster is asked.
	a, homes = &removalLedgerFake{}, &removerFake{}

	if _, err := removeHomeOf(ctx, a, homes, 9, 10, "operator \xff", "r9"); !errors.Is(err,
		alloc.ErrHomeRemovalRefused) || len(homes.calls) != 0 {
		t.Fatalf("a removal by an invalid name: %v, the cluster asked %v; want it refused, nothing asked", err,
			homes.calls)
	}

	a, homes = &removalLedgerFake{beginErr: fmt.Errorf("%w: removal r9 is not open", alloc.ErrHomeRemovalRefused)},
		&removerFake{}

	if _, err := removeHomeOf(ctx, a, homes, 9, 10, "operator", "r9"); !errors.Is(err, alloc.ErrHomeRemovalRefused) ||
		slices.Contains(homes.calls, "remove org 9 user 10") {
		t.Fatalf("a refused resume: %v, the cluster asked %v; want it refused, nothing removed", err, homes.calls)
	}
}
