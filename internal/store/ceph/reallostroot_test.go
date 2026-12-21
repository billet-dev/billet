//go:build linux

package ceph

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/realsandbox"
)

// A LOST HOST'S ROOT ON A REAL CLUSTER (#2336), through the client billet runs:
//
//   - one a VMM's host still maps is refused, by its watcher;
//   - one a clone reads is refused, the clone in the pool and then in the trash, where rbd names it only when asked for
//     every one;
//   - one holding a snapshot nobody named is refused, and each refusal leaves its snapshots as they were;
//   - and the case it exists for: a root lost carrying a suspension keeps that suspension's discard refused, its own
//     discard removes it, asked again it is already gone, and the suspension's discard is then done.
//
// Opt-in, because it writes to a pool and maps a device, as root: BILLET_REAL_CEPH_LOSTROOT=1, with BILLET_CEPH_RBD
// naming the rbd command and the pools and client as TestARealCapturesGenerationIsRemovedByItsExactName takes them.
func TestARealLostRootIsDiscardedOnlyWhenNothingWantsIt(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_LOSTROOT") != "1" {
		t.Skip("BILLET_REAL_CEPH_LOSTROOT is unset; this test writes to a real Ceph pool and maps a device")
	}

	bin := os.Getenv("BILLET_CEPH_RBD")
	// NEVER PRODUCTION'S CLUSTER OR POOLS (#1701), refused before anything is made.
	// The fsid it proved is what every command, raw or billet's, is bound to (#2369).
	cfg, fsid := realsandbox.CephProved(t, realsandbox.StoreCeph)

	// ENDED BEFORE THE RUN'S OWN BOUND, whose panic would run no cleanup and leave what was made.
	bounded := t.Context()

	if by, ok := t.Deadline(); ok {
		var cancel context.CancelFunc

		bounded, cancel = context.WithDeadline(bounded, by.Add(-4*time.Minute))
		defer cancel()
	}

	raw := bindSandbox(bounded, t, bin, cfg, fsid)

	c, err := New(cfg, WithBinary(bin))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, _, err := c.PinStore(raw, c.storeIDOf(fsid))
	if err != nil {
		t.Fatalf("PinStore: %v", err)
	}

	must := func(args ...string) string {
		t.Helper()

		out, err := realRBD(raw, bin, cfg, append([]string{"--rbd_blocklist_on_break_lock", "false"}, args...)...)
		if err != nil {
			t.Fatalf("rbd %v: %v: %s", args, err, out)
		}

		return strings.TrimSpace(string(out))
	}

	// made is an image of a fresh name, removed wherever it is at the end.
	made := func(create func(image string)) (string, string) {
		t.Helper()

		name, image := realBuilderClone(t, cfg.CachePool)

		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(raw), 3*time.Minute)
			defer cancel()

			// ONE STILL MAPPED IS LEFT FOR A PERSON: the host's one kernel client carries every other image mapped on it,
			// so nothing here is unmapped but by the step that mapped it.
			if id, ok := realMappingOf(t, name); ok {
				t.Errorf("cleanup: %s is still mapped as /dev/rbd%s, so it is left for a person", image, id)

				return
			}

			realRemoveClone(ctx, t, bin, cfg, name)
		})

		create(image)

		return name, image
	}

	create := func(image string) {
		must("create", image, "--size", "64M", "--image-feature", "layering,exclusive-lock,object-map,fast-diff")
	}
	idOf := func(name string) string { return strings.TrimPrefix(name, "billet-") }
	snaps := func(image string) []string {
		t.Helper()

		return realSnapshotNames(t, must("--format", "json", "snap", "ls", image))
	}

	const deployment = "real-lost-root"

	// THE GENERATION AND THE WORKSPACE ARE FRESH IDS, as billet's are.
	genName, _ := realBuilderClone(t, cfg.CachePool)
	wsName, _ := realBuilderClone(t, cfg.CachePool)
	generation, workspace := idOf(genName), idOf(wsName)

	refused := func(step, compute, image, want string, held []string) {
		t.Helper()

		err := c.DiscardLostRoot(ctx, compute, deployment, []string{generation})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: DiscardLostRoot = %v, want a refusal saying %q", step, err, want)
		}

		if got := snaps(image); !slices.Equal(got, held) {
			t.Errorf("%s: the refused root holds the snapshots %v, want %v as before", step, got, held)
		}
	}

	name, image := made(create)
	compute := idOf(name)

	// A HOST STILL MAPS IT.
	device := must("device", "map", image)
	// SAID AT ONCE, outside the test's own log, which a run cut short may never print.
	fmt.Fprintf(os.Stderr, "mapped %s as %s\n", image, device)

	// THE DEVICE UNMAPPED IS PROVED THE ONE THIS MAP MADE, by its pool, its image and its cluster, never by its number.
	attr := func(name string) string {
		raw, err := os.ReadFile(filepath.Join(realRBDDevices, strings.TrimPrefix(device, "/dev/rbd"), name))
		if err != nil {
			t.Fatalf("read %s's %s, so it is left mapped for a person: %v", device, name, err)
		}

		return strings.TrimSpace(string(raw))
	}

	refused("mapped", compute, image, "is open by client.", nil)

	if attr("pool") != cfg.CachePool || attr("name") != name || attr("cluster_fsid") != fsid {
		t.Fatalf("%s is %s/%s of cluster %s, not this test's %s of %s, so it is left for a person", device, attr("pool"),
			attr("name"), attr("cluster_fsid"), image, fsid)
	}

	must("device", "unmap", device)

	if id, ok := realMappingOf(t, name); ok {
		t.Fatalf("%s is still mapped as /dev/rbd%s after its unmap", image, id)
	}

	// IT CARRIES A SUSPENSION, as a host lost while it suspended the workspace left it.
	if err := c.SnapshotSuspension(ctx, name, deployment, workspace, generation); err != nil {
		t.Fatalf("SnapshotSuspension: %v", err)
	}

	// A CLONE READS IT, in the pool and then in the trash.
	child, childImage := made(func(clone string) { must("clone", image+"@"+generation, clone) })
	refused("cloned", compute, image, "is read by its clones", []string{generation})
	must("trash", "mv", childImage)
	refused("cloned, the clone in the trash", compute, image, "is read by its clones", []string{generation})
	realRemoveClone(raw, t, bin, cfg, child)

	// IT HOLDS A SNAPSHOT NOBODY NAMED.
	must("snap", "create", image+"@nobody-named-this")
	refused("an unnamed snapshot", compute, image, "which nothing named as finished with",
		[]string{generation, "nobody-named-this"})
	must("snap", "rm", image+"@nobody-named-this")

	// THE DEADLOCK: the suspension's discard waits for this root, and goes once it has gone.
	if err := c.DiscardSuspended(ctx, generation, deployment, workspace); err == nil ||
		!strings.Contains(err.Error(), "is carried by "+name) {
		t.Errorf("the suspension's discard beside the lost root = %v, want it carried", err)
	}

	for _, ask := range []string{"first", "again"} {
		if err := c.DiscardLostRoot(ctx, compute, deployment, []string{generation}); err != nil {
			t.Fatalf("DiscardLostRoot, asked %s: %v", ask, err)
		}
	}

	if listed, err := c.imageExists(ctx, image); err != nil || listed {
		t.Errorf("after its discard the pool lists the root: %t (%v)", listed, err)
	}

	if err := c.DiscardSuspended(ctx, generation, deployment, workspace); err != nil {
		t.Errorf("the suspension's discard once the root is gone: %v", err)
	}

	// AND THE TRASH CAN DELETE IT, which it never could an image still holding a snapshot.
	must("trash", "rm", cfg.CachePool+"/"+realTrashID(t, must("--format", "json", "trash", "ls", cfg.CachePool), name))
}

// realRBDDevices is where the kernel names the images it maps.
const realRBDDevices = "/sys/bus/rbd/devices"

// realMappingOf is the kernel's device id of the image named name, a fresh one of this test's own, and whether there is
// one; a table that cannot be read fails the test.
func realMappingOf(t *testing.T, name string) (string, bool) {
	t.Helper()

	entries, err := os.ReadDir(realRBDDevices)
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read the kernel's rbd devices: %v", err)
	}

	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(realRBDDevices, e.Name(), "name"))

		switch {
		case os.IsNotExist(err), errors.Is(err, syscall.ENODEV):
			// ANOTHER'S, unmapped since the listing or as it is read.
		case err != nil:
			t.Fatalf("read the kernel's rbd device %s: %v", e.Name(), err)
		case strings.TrimSpace(string(raw)) == name:
			return e.Name(), true
		}
	}

	return "", false
}
