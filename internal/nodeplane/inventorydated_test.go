package nodeplane

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// A LIST IS DATED BY ITS MARKER FROM VersionInventoryDated, AND BY ITS ARRIVAL BELOW IT (#1163).
//
// From the version, a reconciliation's list is dated by the marker its process held before it
// began the list: one this plane gave, on its own clock, dates it, and anything else (none, one it
// cannot read, one another plane gave, one later than its clock) dates nothing, never "now". A
// registration's
// own list there dates nothing either, taken before its registration gave it a marker. Below the
// version both are dated by their arrival, as they always were.
func TestAListIsDatedByItsMarkerFromTheVersionAndByItsArrivalBelowIt(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)
	earlier := now.Add(-time.Minute)

	const mine, theirs = "0123456789abcdef", "fedcba9876543210"

	for _, tc := range []struct {
		name   string
		wire   int
		marker string
		want   time.Time
	}{
		{"a marker this plane gave", nodeapi.VersionInventoryDated, nodeapi.FormatListedAfter(mine, earlier), earlier},
		{"a marker another plane gave", nodeapi.VersionInventoryDated, nodeapi.FormatListedAfter(theirs, earlier),
			time.Time{}},
		{"a time with no issuer", nodeapi.VersionInventoryDated, earlier.Format(time.RFC3339Nano), time.Time{}},
		{"no marker", nodeapi.VersionInventoryDated, "", time.Time{}},
		{"a marker it cannot read", nodeapi.VersionInventoryDated, "yesterday", time.Time{}},
		{"a marker later than its clock", nodeapi.VersionInventoryDated,
			nodeapi.FormatListedAfter(mine, now.Add(time.Second)), time.Time{}},
		{"below the version, whatever it sent", nodeapi.VersionInventoryDated - 1,
			nodeapi.FormatListedAfter(mine, earlier), now},
		{"below the version, nothing sent", nodeapi.VersionInventoryDated - 1, "", now},
	} {
		if got := reconcileListed(tc.wire, tc.marker, mine, now); !got.Equal(tc.want) {
			t.Errorf("%s: a reconciliation at v%d is dated %v, want %v", tc.name, tc.wire, got, tc.want)
		}
	}

	if got := registrationListed(nodeapi.VersionInventoryDated, now); !got.IsZero() {
		t.Errorf("a registration's list at the version is dated %v, want nothing", got)
	}

	if got := registrationListed(nodeapi.VersionInventoryDated-1, now); !got.Equal(now) {
		t.Errorf("a registration's list below the version is dated %v, want its arrival %v", got, now)
	}
}

// A REGISTRATION AND A RECONCILIATION ANSWER A MARKER FROM THE VERSION, AND THE PLANE DATES BY IT
// (#1163): the registration's list reaches the resolver undated, its answer carries the ledger's
// time (the registrar's InventoryMark, the clock the resolver judges by, never the plane's own),
// and a reconciliation carrying that marker back reaches the resolver dated by it. Below the
// version the answer carries none and both lists are dated by their arrival.
func TestTheResolverIsGivenTheDateTheWireCarries(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)

	for _, wire := range []int{nodeapi.VersionInventoryDated - 1, nodeapi.VersionInventoryDated} {
		reg := &datingRegistrar{mark: now}
		p := testPlane(t, WithRegistrar(reg))

		node := releasedNode()
		node.Version, node.InventoryKnown, node.Instances = wire, true, []string{}

		res, err := p.Register(t.Context(), node)
		if err != nil {
			t.Fatalf("v%d: register: %v", wire, err)
		}

		dated := wire >= nodeapi.VersionInventoryDated

		switch {
		case dated && res.ListedAfter != nodeapi.FormatListedAfter(p.markerIssuer, now):
			t.Errorf("v%d: the registration answered the marker %q, want the ledger's time", wire, res.ListedAfter)
		case !dated && res.ListedAfter != "":
			t.Errorf("v%d: the registration answered the marker %q to a process that cannot read it",
				wire, res.ListedAfter)
		}

		marker := nodeapi.FormatListedAfter(p.markerIssuer, now.Add(-time.Minute))
		if _, err := p.ReconcileInventory(t.Context(), node.Node, node.Incarnation, nil, marker); err != nil {
			t.Fatalf("v%d: reconcile: %v", wire, err)
		}

		listed := reg.listedDates()
		if len(listed) != 2 {
			t.Fatalf("v%d: the resolver was asked %d times, want the registration's and the reconciliation's",
				wire, len(listed))
		}

		want := []time.Time{now, now}
		if dated {
			want = []time.Time{{}, now.Add(-time.Minute)}
		}

		for i, what := range []string{"the registration's list", "the reconciliation's list"} {
			if !listed[i].Equal(want[i]) {
				t.Errorf("v%d: %s reached the resolver dated %v, want %v", wire, what, listed[i], want[i])
			}
		}
	}
}

// datingRegistrar records the date each list reached the resolver with.
type datingRegistrar struct {
	recordingRegistrar

	// mark is what InventoryMark answers: the ledger's clock, as the test sets it.
	mark time.Time

	datesMu sync.Mutex
	dates   []time.Time
}

func (r *datingRegistrar) InventoryMark() time.Time { return r.mark }

func (r *datingRegistrar) ResolveQuarantineFor(
	_ context.Context, _ string, _ []string, _ int64, listed time.Time,
) (int, error) {
	r.datesMu.Lock()
	defer r.datesMu.Unlock()

	r.dates = append(r.dates, listed)

	return 0, nil
}

// listedDates is the date each list reached the resolver with, in order.
func (r *datingRegistrar) listedDates() []time.Time {
	r.datesMu.Lock()
	defer r.datesMu.Unlock()

	return slices.Clone(r.dates)
}

// A SWEEP CARRIES ITS OWN MARKER, the ledger's time as it is queued (#1163): the node lists only once
// the command reaches it, so its list is dated by the sweep with no wait for a marker an earlier
// answer gave.
func TestASweepCarriesTheLedgersTimeAsItsMarker(t *testing.T) {
	t.Parallel()

	queued := time.Date(2026, 12, 18, 21, 0, 0, 0, time.UTC)
	reg := &datingRegistrar{mark: queued}
	p := testPlane(t, WithRegistrar(reg), WithCommandTimeout(10*time.Second))

	node := releasedNode()
	node.Version = nodeapi.VersionInventoryDated

	if _, err := p.Register(t.Context(), node); err != nil {
		t.Fatalf("register: %v", err)
	}

	got := make(chan nodeapi.Command, 1)

	go func() {
		cmd, ok, err := p.Poll(t.Context(), node.Node, node.Incarnation)
		if err != nil || !ok {
			close(got)

			return
		}

		got <- cmd

		if err := p.Result(node.Node, node.Incarnation, nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
			t.Errorf("Result: %v", err)
		}
	}()

	if err := p.NewRunner().Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	cmd, ok := <-got
	if !ok || cmd.Kind != nodeapi.CommandSweep {
		t.Fatalf("the node was handed %+v, want the sweep", cmd)
	}

	if want := nodeapi.FormatListedAfter(p.markerIssuer, queued); cmd.ListedAfter != want {
		t.Errorf("the sweep carried the marker %q, want this plane's, the ledger's time as it was queued, %q",
			cmd.ListedAfter, want)
	}
}

// A RECONCILIATION'S ANSWER CARRIES THIS PLANE'S MARKER ON THE LEDGER'S CLOCK, FROM THE VERSION
// (#1163): the next list's, as a registration's answer does, and none to a process below it, which
// could not send it back.
func TestAReconciliationsAnswerCarriesThisPlanesMarkerFromTheVersion(t *testing.T) {
	t.Parallel()

	ledgerNow := time.Date(2026, 12, 18, 22, 0, 0, 0, time.UTC)

	for _, wire := range []int{nodeapi.VersionInventoryDated - 1, nodeapi.VersionInventoryDated} {
		reg := &datingRegistrar{mark: ledgerNow}
		p := testPlane(t, WithRegistrar(reg))
		h := &handler{plane: p}

		node := releasedNode()
		node.Version = wire

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("v%d: register: %v", wire, err)
		}

		raw, err := json.Marshal(nodeapi.ReconcileRequest{Instances: []string{}})
		if err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/nodes/n1/reconcile",
			bytes.NewReader(raw))
		req.SetPathValue("node", node.Node)
		req.Header.Set(nodeapi.HeaderIncarnation, node.Incarnation)

		rec := httptest.NewRecorder()
		h.reconcile(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("v%d: reconcile answered %d: %s", wire, rec.Code, rec.Body)
		}

		var res nodeapi.ReconcileResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("v%d: read the answer: %v", wire, err)
		}

		want := ""
		if wire >= nodeapi.VersionInventoryDated {
			want = nodeapi.FormatListedAfter(p.markerIssuer, ledgerNow)
		}

		if res.ListedAfter != want {
			t.Errorf("v%d: the reconciliation answered the marker %q, want %q", wire, res.ListedAfter, want)
		}
	}
}

// EACH PLANE'S MARKERS ARE ITS OWN (#1163): two planes built alike name different issuers, so a
// marker one gave dates nothing at the other, whose clock it is not on.
func TestEachPlanesMarkersAreItsOwn(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)
	a, b := testPlane(t), testPlane(t)

	if a.markerIssuer == "" || a.markerIssuer == b.markerIssuer {
		t.Fatalf("two planes name the issuers %q and %q, want two of their own", a.markerIssuer, b.markerIssuer)
	}

	marker := nodeapi.FormatListedAfter(a.markerIssuer, now.Add(-time.Minute))

	if got := reconcileListed(nodeapi.VersionInventoryDated, marker, b.markerIssuer, now); !got.IsZero() {
		t.Errorf("one plane's marker is dated %v at another, want nothing", got)
	}

	if got := reconcileListed(nodeapi.VersionInventoryDated, marker, a.markerIssuer, now); got.IsZero() {
		t.Error("a plane's own marker dates nothing at it")
	}
}
