package app

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/thinpool"
	"github.com/billet-dev/billet/internal/thinroot"
)

// A POOL NODE'S OWN VOLUME IS ALWAYS ITS TO DISCARD (#1383): the judge a forget asks without opening the
// pool answers a root recorded in the pool held, asking no store, as the pool's disk does; a forget then
// refuses it. The client is nil, so a judge that asked the store would panic.
func TestAPoolNodesOwnVolumeIsNeverForgotten(t *testing.T) {
	t.Parallel()

	if err := (poolStoreJudge{}).RootStoreHolds(t.Context(), "billet-0123456789abcdef", thinroot.RootStore); err != nil {
		t.Fatalf("a root recorded in the pool = %v, want it held", err)
	}
}

// A NODE CONFIGURED WITH A ROOT POOL JUDGES BY THE POOL (#1383): the disk a forget is asked of holds the
// pool's own record, and one with no pool judges by the store alone.
func TestAForgetJudgesAPoolNodeByItsPool(t *testing.T) {
	t.Parallel()

	pool := &config.Config{Node: &config.NodeConfig{Firecracker: &config.FirecrackerConfig{
		RootPool: &config.RootPoolConfig{}}}}

	stores, ok := forgetRootDisk(pool, nil).(poolStoreJudge)
	if !ok {
		t.Fatalf("a pool node's forget judges by %T, want the pool's judgement", forgetRootDisk(pool, nil))
	}

	if err := stores.RootStoreHolds(t.Context(), "billet-0123456789abcdef", thinroot.RootStore); err != nil {
		t.Fatalf("a pool node's own volume = %v, want it held", err)
	}

	plain := &config.Config{Node: &config.NodeConfig{Firecracker: &config.FirecrackerConfig{}}}
	if _, ok := forgetRootDisk(plain, nil).(poolStoreJudge); ok {
		t.Fatal("a node with no pool judges by the pool's judgement")
	}
}

// A VOLUME THE POOL'S REGISTRY NAMES IS NEVER FORGOTTEN, POOL CONFIGURED OR NOT (#1383): the pool's purge
// discards it once the pool is named again, and a forget before then would leave it on the pool for good.
func TestAForgetRefusesALeaseThePoolsRegistryNames(t *testing.T) {
	t.Parallel()

	const lease = "billet-0123456789abcdef"

	dir := t.TempDir()

	reg, err := thinpool.OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.RecordOrigin("billet-origin-0", "ubuntu@g0"); err != nil {
		t.Fatal(err)
	}

	if _, err := reg.Reserve(lease, "billet-origin-0"); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Node: &config.NodeConfig{StateDir: dir, Provider: config.ProviderFirecracker,
		Firecracker: &config.FirecrackerConfig{}, Ceph: &config.CephConfig{}}}

	if _, err := ForgetRoot(t.Context(), cfg, lease); err == nil || !strings.Contains(err.Error(), "registry still names") {
		t.Fatalf("ForgetRoot of a lease the pool's registry names = %v, want it refused", err)
	}

	if err := refuseRegisteredVolume(dir, "billet-fedcba9876543210"); err != nil {
		t.Fatalf("a lease the registry does not name = %v, want it passed on", err)
	}
}
