package app

import (
	"errors"
	"io"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/version"
)

// THE CONTROLLER'S ALLOCATOR MINTS A POOL TOKEN UNDER ITS OWN BUILD (#1591), the release a
// pool host's boot holds it to (#1558): a token the control plane's allocator mints is
// spent by the operator's allocator over the same ledger, which is this build too, and
// refused by one of another release. Assembled as the CLI assembles it, so a controller
// built without its release fails here rather than refusing every pool host.
func TestTheControllersPoolTokensNameItsBuild(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Server: &config.ServerConfig{
		Listen: "127.0.0.1:0", IdentityDir: ledgertest.Dir(t), MaxVCPU: 8, MaxMemory: 16 * config.GiB,
	}}

	cp, err := OpenControlPlane(t.Context(), cfg, Host{
		ServerAccess: noIdentityAccess, AuthorityLock: noIdentityAccess,
		Ready: func() error { return nil }, Status: func(string) error { return nil }, Out: io.Discard,
	}, nil, ControlPlaneOptions{})
	if err != nil {
		t.Fatalf("OpenControlPlane: %v", err)
	}

	t.Cleanup(func() { _ = cp.Close() })

	ctx := t.Context()
	order := alloc.PoolOrder{ID: "pa", Source: "aws-metal", Scope: "aws:x", Shape: "z1d.metal", Arch: config.ArchX64}

	if err := cp.allocator.RecordPoolOrder(ctx, order); err != nil {
		t.Fatal(err)
	}

	tok, err := cp.allocator.NewPoolJoinToken(ctx, "pa", time.Hour)
	if err != nil {
		t.Fatalf("the controller's allocator mints no pool token: %v", err)
	}

	if err := cp.allocator.PoolOrderPlaced(ctx, "pa", "i-pa"); err != nil {
		t.Fatal(err)
	}

	other, err := alloc.New(cp.db, allocatorLimits(cfg), cfg.Tiers, alloc.WithRelease(version.Build()+"-another"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := other.RequestEnrollmentWithToken(ctx, alloc.PoolNodeName("pa"), "SHA256:k", "csr", tok); !errors.Is(err, alloc.ErrPoolTokenRelease) {
		t.Fatalf("a plane of another release spent the controller's token: %v", err)
	}

	// THE REFUSAL HELD THE ORDER, so a person releases it before this build's host asks.
	if err := cp.allocator.ReleasePoolJoin(ctx, "pa"); err != nil {
		t.Fatalf("a person releases the hold: %v", err)
	}

	operator, err := NewAllocator(cfg, cp.db)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := operator.RequestEnrollmentWithToken(ctx, alloc.PoolNodeName("pa"), "SHA256:k", "csr", tok); err != nil {
		t.Fatalf("this build's operator allocator could not spend the controller's token: %v", err)
	}
}
