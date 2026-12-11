package alloc

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// A POOL HOST STILL IMPORTING ITS IMAGE IS NO READY HOST, COUNTED IN THE LEDGER'S OWN READ
// (#1544): the serving count and the release's transaction both judge each serving host by
// what its node said, so a release at the floor is refused while the only other host is
// importing, an importing host's own release takes nothing from the floor, and past the
// import window it counts again.
func TestAnImportingPoolHostIsNoReadyHost(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	a := poolAllocator(t, &now)
	ctx := t.Context()

	join := func(id, serial string, known bool, images ...string) {
		t.Helper()

		tok := placedOrder(t, a, id)
		if _, err := a.AdmitPoolEnrollment(ctx, admission(t, a, id, "SHA256:"+id, tok, serial)); err != nil {
			t.Fatalf("admit %s: %v", id, err)
		}
		if _, err := a.RegisterNode(ctx, NodeRegistration{Name: PoolNodeName(id), Provider: config.ProviderFirecracker,
			VCPU: 8, Memory: 32 * config.GiB, Architectures: []config.Arch{config.ArchX64},
			WireMin: 12, WireMax: GuestImagesWireVersion, WireVersion: GuestImagesWireVersion,
			GuestImagesKnown: known, GuestImages: images}); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
	}

	join("pa", "0a", true, "ubuntu-2404-x64")
	join("pb", "0b", false)

	ready := PoolReady{Images: map[config.Arch][]string{config.ArchX64: {"ubuntu-2404-x64"}},
		ImportedBy: now.Add(-2 * time.Hour)}

	if serving, err := a.PoolServingHosts(ctx, ready); err != nil || serving[config.ArchX64] != 1 {
		t.Fatalf("ready hosts = %v, %v; want pa alone, pb importing", serving, err)
	}
	if serving, err := a.PoolServingHosts(ctx, PoolReady{}); err != nil || serving[config.ArchX64] != 2 {
		t.Fatalf("serving hosts asking no image = %v, %v; want both", serving, err)
	}
	// PAST THE WINDOW, a host still without its image is no host the pool waits for.
	if serving, err := a.PoolServingHosts(ctx, PoolReady{Images: ready.Images, ImportedBy: now}); err != nil ||
		serving[config.ArchX64] != 2 {
		t.Fatalf("ready hosts past the import window = %v, %v; want both", serving, err)
	}

	now = now.Add(time.Hour)
	cutoff := now.Add(-20 * time.Minute)

	if err := a.ReleaseIdlePoolHost(ctx, "pa", cutoff, 1, "idle", ready); !errors.Is(err, ErrPoolAtFloor) {
		t.Fatalf("releasing the only ready host beside an importing one, at a floor of 1, answered %v", err)
	}
	if o := readOrder(t, a, "pa"); !o.ReleaseRequested.IsZero() {
		t.Fatal("a release refused at the floor was recorded")
	}
	// AN IMPORTING HOST'S OWN RELEASE TAKES NOTHING FROM THE FLOOR.
	if err := a.ReleaseIdlePoolHost(ctx, "pb", cutoff, 1, "idle", ready); err != nil {
		t.Fatalf("releasing the importing host at a floor of 1: %v", err)
	}
}

// THE POOL READS WHETHER A JOINED HOST'S NODE IS LIVE AND WHETHER DRAINED (#1544), as the
// ledger holds them.
func TestThePoolReadsWhetherAJoinedHostsNodeIsLiveAndDrained(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	a := poolAllocator(t, &now)
	ctx := t.Context()
	joinedPoolHost(t, a, "pa", "0a")

	read := func() PoolIdleHost {
		t.Helper()

		idle, err := a.PoolIdleHosts(ctx)
		if err != nil || len(idle) != 1 {
			t.Fatalf("PoolIdleHosts = %+v, %v; want pa's", idle, err)
		}

		return idle[0]
	}
	exec := func(stmt string) {
		t.Helper()
		if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, stmt, PoolNodeName("pa"))

			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	if h := read(); !h.Live || h.Drained {
		t.Fatalf("a registered node reads live %v, drained %v; want live, not drained", h.Live, h.Drained)
	}
	exec(`UPDATE nodes SET drained = 1 WHERE name = $1`)
	if h := read(); !h.Live || !h.Drained {
		t.Fatalf("a drained node reads live %v, drained %v; want both", h.Live, h.Drained)
	}
	exec(`UPDATE nodes SET live = 0 WHERE name = $1`)
	if h := read(); h.Live || !h.Drained {
		t.Fatalf("a node not live reads live %v, drained %v; want not live, drained", h.Live, h.Drained)
	}
}
