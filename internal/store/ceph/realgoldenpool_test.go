//go:build linux

package ceph

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"testing"

	"github.com/billet-dev/billet/internal/realsandbox"
)

// A GOLDEN'S DISK NAMES THE IMAGE POOL IT WAS CLONED FROM, on real Ceph (#2412): a node of that pool is told it is
// its own, and one of another pool, whose image has the same name, that it is not. Opt-in, because it writes to
// real pools: BILLET_REAL_GOLDEN_POOLS=1 with the variables TestARealOrigin reads, and BILLET_CEPH_NEXT_IMAGE_POOL
// naming a second image pool of that throwaway cluster.
func TestARealGoldenNamesItsImagePool(t *testing.T) {
	if os.Getenv("BILLET_REAL_GOLDEN_POOLS") != "1" {
		t.Skip("BILLET_REAL_GOLDEN_POOLS is unset; this test writes to real Ceph pools")
	}

	bin := os.Getenv("BILLET_CEPH_RBD")
	// NEVER PRODUCTION'S CLUSTER OR POOLS (#1701), refused before anything is made.
	cfg := realsandbox.Ceph(t, realsandbox.StoreCeph)
	next := cfg
	next.ImagePool = os.Getenv("BILLET_CEPH_NEXT_IMAGE_POOL")

	if next.ImagePool == "" || next.ImagePool == cfg.ImagePool {
		t.Fatalf("BILLET_CEPH_NEXT_IMAGE_POOL is %q, want a second image pool", next.ImagePool)
	}

	rbd := func(args ...string) {
		t.Helper()

		if out, err := exec.CommandContext(t.Context(), bin, append(realsandbox.CephArgs(cfg), args...)...).CombinedOutput(); err != nil {
			t.Fatalf("rbd %v: %v: %s", args, err, out)
		}
	}
	remove := func(image string) {
		t.Cleanup(func() {
			for _, args := range [][]string{{"snap", "purge", image}, {"rm", image}} {
				if out, err := exec.CommandContext(context.WithoutCancel(t.Context()), bin,
					append(realsandbox.CephArgs(cfg), args...)...).CombinedOutput(); err != nil {
					t.Logf("cleanup: rbd %v: %v: %s", args, err, out)
				}
			}
		})
	}

	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	id := hex.EncodeToString(nonce)

	const generation = "g20261223000000"

	image := "billet-test-goldenpool-" + id
	for _, pool := range []string{cfg.ImagePool, next.ImagePool} {
		rbd("create", pool+"/"+image, "--size", "16M")
		remove(pool + "/" + image)
		rbd("snap", "create", pool+"/"+image+"@"+generation)
	}

	golden := GoldenPrefix + id
	rbd("clone", "--rbd-default-clone-format", "2", cfg.ImagePool+"/"+image+"@"+generation, cfg.CachePool+"/"+golden)
	remove(cfg.CachePool + "/" + golden)
	rbd("snap", "create", cfg.CachePool+"/"+golden+"@"+generation)

	here, err := New(cfg, WithBinary(bin), WithCephBinary(os.Getenv("BILLET_CEPH_CLI")))
	if err != nil {
		t.Fatal(err)
	}

	elsewhere, err := New(next, WithBinary(bin), WithCephBinary(os.Getenv("BILLET_CEPH_CLI")))
	if err != nil {
		t.Fatal(err)
	}

	if ok, err := here.GoldenSourceHere(t.Context(), golden+"@"+generation); err != nil || !ok {
		t.Errorf("a node of the golden's image pool was answered %t, %v", ok, err)
	}

	if ok, err := elsewhere.GoldenSourceHere(t.Context(), golden+"@"+generation); err != nil || ok {
		t.Errorf("a node of another image pool was answered %t, %v", ok, err)
	}
}
