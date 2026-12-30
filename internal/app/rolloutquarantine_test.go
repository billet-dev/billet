package app

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/rollout"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// toldNodes records which nodes a rollout asked to replace their billet.
type toldNodes struct{ names []string }

func (d *toldNodes) Upgrade(_ context.Context, node, release, digest, id string, _ int64) error {
	d.names = append(d.names, node+" "+release+" "+digest+" "+id)

	return nil
}

// A ROLLOUT IS NOT HELD UP BY A LEASE ITS HOST'S ABSENCE QUARANTINED. An upgrade that takes minutes
// outlasts the lease of a job the node had taken over: the host is waited for meanwhile, neither blocked nor
// rolled back, and converges on its registration though the job runs on and its lease is still quarantined.
// It holds the coordinator's decisions; the host's own upgrade is not run here.
func TestARolloutConvergesAHostWhoseLeaseWasQuarantinedMeanwhile(t *testing.T) {
	const host, before, target = "epyc-1", "v0.93.0", "v0.94.0"

	now := time.Date(2026, time.December, 29, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	tier := config.Tier{Label: "linux", Provider: config.ProviderDocker, VCPU: 4, Memory: 8 * config.GiB,
		Image: "ghcr.io/actions/actions-runner:latest", GuestOS: config.GuestLinux}
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, []config.Tier{tier},
		alloc.WithClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	register := func(release, incarnation string) {
		t.Helper()

		if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{Name: host, Release: release,
			Provider: config.ProviderDocker, VCPU: 16, Memory: 64 * config.GiB, Incarnation: incarnation,
			WireMin: nodeapi.MinVersion, WireMax: nodeapi.Version, WireVersion: nodeapi.Version}); err != nil {
			t.Fatal(err)
		}
	}
	register(before, strings.Repeat("a", 32))

	lease, err := a.Reserve(t.Context(), tier.Label)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Assign(t.Context(), lease.ID, lease.Epoch, 7, 7); err != nil {
		t.Fatal(err)
	}
	if err := a.Bind(t.Context(), lease.ID, lease.Epoch, host); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []alloc.Phase{alloc.PhaseLaunching, alloc.PhaseCustody} {
		if err := a.Advance(t.Context(), lease.ID, lease.Epoch, phase); err != nil {
			t.Fatal(err)
		}
	}

	store := rollout.New(db)
	r, err := store.Start(t.Context(), rollout.StartRequest{TargetVersion: target,
		TargetDigest: strings.Repeat("b", 64), PriorVersion: before, Policy: rollout.DefaultPolicy(),
		CreatedBy: "test", Nodes: []string{host}})
	if err != nil {
		t.Fatal(err)
	}
	told := &toldNodes{}
	c := rollout.NewCoordinator(store, LedgerFleet{Alloc: a}, told, target, nodeapi.Version,
		rollout.WithCoordinatorClock(clock), rollout.WithCoordinatorLogger(slog.New(slog.DiscardHandler)))
	tick := func() rollout.Phase {
		t.Helper()

		if err := c.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		nodes, err := store.Nodes(t.Context(), r.ID)
		if err != nil || len(nodes) != 1 {
			t.Fatalf("the rollout covers %+v, %v", nodes, err)
		}

		return nodes[0].Phase
	}
	phase := func() alloc.Phase {
		t.Helper()

		current, err := a.Lease(t.Context(), lease.ID)
		if err != nil {
			t.Fatal(err)
		}

		return current.Phase
	}

	tick() // the control plane is on the target
	if got := tick(); got != rollout.PhaseDraining ||
		!slices.Equal(told.names, []string{host + " " + target + " " + strings.Repeat("b", 64) + " " + r.ID}) {
		t.Fatalf("the host is %s and %v were told, want it told once", got, told.names)
	}

	live := func() rollout.Host {
		t.Helper()

		hosts, err := (LedgerFleet{Alloc: a}).Hosts(t.Context())
		if err != nil || len(hosts) != 1 {
			t.Fatalf("the fleet is %+v, %v", hosts, err)
		}

		return hosts[0]
	}

	// THE HOST IS AWAY for ten minutes, and its job's lease runs out.
	if err := a.NodeGone(t.Context(), host, live().Epoch); err != nil {
		t.Fatal(err)
	}
	if live().Live {
		t.Fatal("the host is live, so nothing here is about one that is away")
	}
	for range 10 {
		now = now.Add(time.Minute)
		if _, err := a.Reap(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := tick(); got != rollout.PhaseDraining {
			t.Fatalf("a host still upgrading is %s, want it waited for", got)
		}
	}
	if got := phase(); got != alloc.PhaseQuarantine {
		t.Fatalf("the lease is %s, want it quarantined, or nothing here is about one", got)
	}

	register(target, strings.Repeat("c", 32))
	if got := tick(); !got.Converged() {
		t.Fatalf("a host back on the target is %s, want it converged", got)
	}
	if got := phase(); got != alloc.PhaseQuarantine {
		t.Fatalf("the lease is %s, want it quarantined still", got)
	}
	tick()
	if open, err := store.Open(t.Context()); !errors.Is(err, rollout.ErrNoRollout) {
		t.Fatalf("the rollout is still open: %+v, %v", open, err)
	}
	if len(told.names) != 1 {
		t.Fatalf("the host was told %d times", len(told.names))
	}
}
