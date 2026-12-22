//go:build linux

package ceph

import (
	"errors"
	"os"
	"testing"

	"github.com/billet-dev/billet/internal/realsandbox"
)

// A DECLARED CLUSTER ON A REAL ONE (#2398), through the client billet runs: a configuration that reaches the sandbox and
// declares its fsid lists its pool, and the same configuration declaring another is refused every operation. It writes
// nothing.
//
// Opt-in, because it needs a throwaway cluster: BILLET_REAL_CEPH_DECLARED=1, with BILLET_CEPH_RBD naming the rbd command
// and the pools and client as TestARealCapturesGenerationIsRemovedByItsExactName takes them.
func TestARealClusterIsRefusedWhereAnotherIsDeclared(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_DECLARED") != "1" {
		t.Skip("BILLET_REAL_CEPH_DECLARED is unset; this test asks a real Ceph cluster")
	}

	// NEVER PRODUCTION'S CLUSTER OR POOLS (#1701).
	cfg, fsid := realsandbox.CephProved(t, realsandbox.StoreCeph)

	cfg.FSID = fsid

	own, err := New(cfg, WithBinary(os.Getenv("BILLET_CEPH_RBD")))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if got, err := own.StoreID(t.Context()); err != nil || got != own.storeIDOf(fsid) {
		t.Fatalf("StoreID = %q, %v; want the declared cluster's", got, err)
	}

	if _, err := own.list(t.Context(), cfg.CachePool); err != nil {
		t.Fatalf("list the declared cluster's pool: %v", err)
	}

	cfg.FSID = pinFSIDA

	other, err := New(cfg, WithBinary(os.Getenv("BILLET_CEPH_RBD")))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := other.StoreID(t.Context()); !errors.Is(err, ErrStoreElsewhere) {
		t.Errorf("StoreID declaring another cluster = %v, want it refused", err)
	}

	if _, _, err := other.PinStore(t.Context(), ""); !errors.Is(err, ErrStoreElsewhere) {
		t.Errorf("a pin declaring another cluster = %v, want it refused", err)
	}

	if _, err := other.list(t.Context(), cfg.CachePool); !errors.Is(err, ErrStoreElsewhere) {
		t.Errorf("a listing declaring another cluster = %v, want it refused", err)
	}
}
