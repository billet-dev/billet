package nodeplane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/workspace"
)

type placementRegistrar struct {
	countingRegistrar
	lease   *alloc.Lease
	err     error
	lookup  func(context.Context, string) (*alloc.Lease, error)
	resolve func(context.Context, string, []string, int64) (int, error)
	// compute is the workspace compute every id is, when set.
	compute *workspace.Compute
}

func (r placementRegistrar) WorkspaceCompute(context.Context, string) (workspace.Compute, error) {
	if r.compute == nil {
		return workspace.Compute{}, alloc.ErrComputeNotFound
	}

	return *r.compute, nil
}

func (r placementRegistrar) Lease(ctx context.Context, id string) (*alloc.Lease, error) {
	if r.lookup != nil {
		return r.lookup(ctx, id)
	}
	return r.lease, r.err
}

func (r placementRegistrar) ResolveQuarantineFor(ctx context.Context, node string, ids []string, epoch int64, _ time.Time) (int, error) {
	if r.resolve != nil {
		return r.resolve(ctx, node, ids, epoch)
	}
	return 0, nil
}

// InventoryMark is the wall clock, as the ledger's is outside a test (#1163).
func (placementRegistrar) InventoryMark() time.Time { return time.Now() }

func TestInProcessRegistrationChecksInventoryPlacement(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		lease   *alloc.Lease
		err     error
		compute *workspace.Compute
		want    bool
	}{
		{name: "own", lease: &alloc.Lease{ID: "l1", Node: "n1"}, want: true},
		{name: "foreign", lease: &alloc.Lease{ID: "l1", Node: "n2"}},
		{name: "unreadable", err: errors.New("ledger unavailable")},
		{name: "ended", err: alloc.ErrLeaseNotFound, want: true},
		// A WORKSPACE'S VMM CHARGED TO ANOTHER NAME (#1081): the same host registering
		// under a new name lists it, and must not take it as an orphan.
		{name: "foreign-compute", err: alloc.ErrLeaseNotFound, compute: &workspace.Compute{
			ID: "l1", Kind: workspace.KindBrowserSession, Phase: workspace.PhaseLaunching, Node: "n2"}},
		{name: "own-compute", err: alloc.ErrLeaseNotFound, want: true, compute: &workspace.Compute{
			ID: "l1", Kind: workspace.KindWorkspace, Phase: workspace.PhaseRunning, Node: "n1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute,
				WithRegistrar(placementRegistrar{lease: tc.lease, err: tc.err, compute: tc.compute}))
			_, err := p.Register(t.Context(), nodeapi.RegisterRequest{
				Version: nodeapi.Version, Node: "n1", Incarnation: "first",
				Provider: config.ProviderDocker, Deployment: deployment,
				VCPU: 8, Memory: 32 * config.GiB, InventoryKnown: true, Instances: []string{"l1"},
			})
			_, owned := p.OwnerOfLease("l1")
			if (err == nil) != tc.want || owned != tc.want {
				t.Fatalf("inventory err=%v owned=%v, want admitted=%v", err, owned, tc.want)
			}
			if (tc.name == "foreign" || tc.name == "foreign-compute") && !errors.Is(err, ErrRefused) {
				t.Fatalf("foreign inventory did not receive a placement refusal: %v", err)
			}
			if tc.name == "unreadable" && !errors.Is(err, tc.err) {
				t.Fatalf("inventory lost its failed ledger read: %v", err)
			}
		})
	}
}

func TestInventoryReadsEachDistinctPlacementOnlyOnce(t *testing.T) {
	t.Parallel()

	calls := 0
	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute,
		WithRegistrar(placementRegistrar{lookup: func(context.Context, string) (*alloc.Lease, error) {
			calls++
			return nil, alloc.ErrLeaseNotFound
		}}))
	ids := make([]string, 1000)
	for i := range ids {
		ids[i] = "orphan"
	}
	_, err := p.Register(t.Context(), nodeapi.RegisterRequest{
		Version: nodeapi.Version, Node: "n1", Incarnation: "first",
		Provider: config.ProviderDocker, Deployment: deployment,
		VCPU: 8, Memory: 32 * config.GiB, InventoryKnown: true, Instances: ids,
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("duplicate inventory caused %d ledger reads, want one", calls)
	}
}

func TestInventoryPlacementReadsLeaveThePlaneAvailableAndRecheckIncarnation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		incarnation string
		replace     bool
	}{
		{name: "current", incarnation: "first"},
		{name: "superseded", incarnation: "first", replace: true},
		{name: "legacy-current"},
		{name: "legacy-superseded", replace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			entered, proceed := make(chan struct{}), make(chan struct{})
			resolutions := 0
			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute,
				WithRegistrar(placementRegistrar{lookup: func(ctx context.Context, _ string) (*alloc.Lease, error) {
					close(entered)
					select {
					case <-proceed:
						return &alloc.Lease{ID: "l1", Node: "n1"}, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}, resolve: func(context.Context, string, []string, int64) (int, error) {
					resolutions++
					return 0, nil
				}}))
			_, err := p.Register(t.Context(), nodeapi.RegisterRequest{
				Version: nodeapi.Version, Node: "n1", Incarnation: tc.incarnation,
				Provider: config.ProviderDocker, Deployment: deployment,
				VCPU: 8, Memory: 32 * config.GiB,
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, reconcileErr := p.ReconcileInventory(ctx, "n1", tc.incarnation, []string{"l1"}, nodeapi.FormatListedAfter(p.markerIssuer, p.now()))
				done <- reconcileErr
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				cancel()
				<-done
				t.Fatal("reconciliation never reached the placement read")
			}
			if !p.mu.TryLock() {
				close(proceed)
				<-done
				t.Fatal("a blocked placement read holds the shared plane mutex")
			}
			if tc.replace {
				p.nodes["n1"].incarnation = "replacement"
				p.nodes["n1"].ledgerEpoch++
			}
			p.mu.Unlock()
			close(proceed)
			err = <-done
			_, owned := p.OwnerOfLease("l1")
			if tc.replace {
				if !errors.Is(err, ErrSuperseded) || owned || resolutions != 0 {
					t.Fatalf("superseded inventory err=%v owned=%v resolutions=%d", err, owned, resolutions)
				}
			} else if err != nil || owned != (tc.incarnation != "") || resolutions != 1 {
				t.Fatalf("current inventory err=%v owned=%v resolutions=%d", err, owned, resolutions)
			}
		})
	}
}

// A REGISTRATION WHOSE RESOLUTION COULD NOT ESTABLISH THE CLAIM LEAVES ITS INVENTORY UNKNOWN
// (#1173), in the plane's own register; the wire's handler, which every node registers through,
// is TestARegistrationUnderALostClaimLeavesItsInventoryUnknownOnTheWire.
//
// The quarantine resolver's cleanup is best effort, its authority is not, as at /reconcile. A
// failure inside its transaction (alloc.ErrQuarantineUnresolved) still takes the inventory as
// known, so a healthy host stays in the fleet. Any other failure, the controller's claim lost or
// unreadable, leaves it unknown, as a registration that carried none does.
func TestARegistrationWhoseResolutionCouldNotEstablishTheClaimAdoptsNothing(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		err   error
		known bool
	}{
		{"resolved", nil, true},
		{"the cleanup failed", fmt.Errorf("%w: a statement failed", alloc.ErrQuarantineUnresolved), true},
		{"the claim was lost", state.ErrLeadershipLost, false},
		{"the ledger is a standby's", state.ErrStandby, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reg := placementRegistrar{
				lease: &alloc.Lease{ID: "l1", Node: "n1"},
				resolve: func(context.Context, string, []string, int64) (int, error) {
					return 0, tc.err
				},
			}
			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(reg))

			if _, err := p.Register(t.Context(), nodeapi.RegisterRequest{
				Version: nodeapi.Version, Node: "n1", Incarnation: "first",
				Provider: config.ProviderDocker, Deployment: deployment,
				VCPU: 8, Memory: 32 * config.GiB, InventoryKnown: true, Instances: []string{"l1"},
			}); err != nil {
				t.Fatalf("register: %v", err)
			}

			if known := p.reconciledNode("n1"); known != tc.known {
				t.Errorf("the registration left its inventory known %v, want %v", known, tc.known)
			}
		})
	}
}
