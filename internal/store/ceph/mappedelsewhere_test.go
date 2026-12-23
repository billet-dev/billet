package ceph

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// otherCluster is a cluster no test runner's operation is pinned to.
const otherCluster = "11111111-1111-4111-8111-111111111111"

// hostMapping is a kernel table whose rbd devices are mapped from the clusters from names, by id; one naming ""
// cannot say which.
func hostMapping(t *testing.T, from map[string]string) Option {
	t.Helper()

	return withSysfs(hostTable(t, "billet-cache", "billet-abc", from))
}

// hostTable is a kernel table under the directory it answers, each device a mapping of pool/name's head.
func hostTable(t *testing.T, pool, name string, from map[string]string) string {
	t.Helper()

	sysfs := t.TempDir()

	for id, fsid := range from {
		addMapping(t, sysfs, id, pool, name, fsid)
	}

	return sysfs
}

// addMapping puts device id in the kernel table under sysfs, a mapping of pool/name's head from fsid, or, with "",
// from a cluster it does not name.
func addMapping(t *testing.T, sysfs, id, pool, name, fsid string) {
	t.Helper()

	dir := deviceDir(sysfs, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	attrs := map[string]string{"pool": pool, "pool_ns": "", "name": name, "current_snap": "-", "client_id": "client42",
		"image_id": "d1d1"}
	if fsid != "" {
		attrs["cluster_fsid"] = fsid
	}

	for attr, value := range attrs {
		if err := os.WriteFile(filepath.Join(dir, attr), []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func deviceDir(sysfs, id string) string { return filepath.Join(sysfs, "bus", "rbd", "devices", id) }

// unmapsOf is what calls asked the kernel to unmap.
func unmapsOf(calls [][]string) []string {
	var asked []string

	for _, call := range calls {
		if i := slices.Index(call, "unmap"); i > 0 && call[i-1] == "device" {
			asked = append(asked, call[len(call)-1])
		}
	}

	return asked
}

// A DISCARD UNMAPS ITS OWN CLUSTER'S MAPPING ALONE (#2394): another cluster's image of the same pool and name, mapped
// here before the configuration moved, stays mapped, one the kernel let go of meanwhile is passed over, and one whose
// cluster cannot be told keeps every mapping and the clone.
func TestADiscardUnmapsItsOwnClustersMappingAlone(t *testing.T) {
	t.Parallel()

	const listed = `[{"id":"1","pool":"billet-cache","name":"billet-abc","snap":"-","device":"/dev/rbd1"},` +
		`{"id":"2","pool":"billet-cache","name":"billet-abc","snap":"-","device":"/dev/rbd2"}]`

	for name, tc := range map[string]struct {
		from    map[string]string
		unmaps  []string
		refused bool
	}{
		"another cluster's":           {from: map[string]string{"1": otherCluster, "2": fakeMonMapFSID}, unmaps: []string{"/dev/rbd2"}},
		"one gone meanwhile":          {from: map[string]string{"2": fakeMonMapFSID}, unmaps: []string{"/dev/rbd2"}},
		"one that cannot say whose":   {from: map[string]string{"1": "", "2": fakeMonMapFSID}, refused: true},
		"both this one's":             {from: map[string]string{"1": fakeMonMapFSID, "2": fakeMonMapFSID}, unmaps: []string{"/dev/rbd1", "/dev/rbd2"}},
		"another cluster's and alone": {from: map[string]string{"1": otherCluster, "2": otherCluster}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCloneFake()
			f.mapped = listed

			err := cloneClient(t, f, hostMapping(t, tc.from)).DiscardRoot(t.Context(), "billet-abc")
			if (err != nil) != tc.refused {
				t.Fatalf("DiscardRoot = %v, want refused %t", err, tc.refused)
			}

			if got := unmapsOf(f.calls); !slices.Equal(got, tc.unmaps) {
				t.Errorf("unmapped %v, want %v", got, tc.unmaps)
			}

			if trashed := slices.ContainsFunc(f.calls, func(call []string) bool {
				return strings.Contains(strings.Join(call, " "), "trash mv")
			}); trashed == tc.refused {
				t.Errorf("the clone went to the trash: %t, want %t", trashed, !tc.refused)
			}
		})
	}
}

// A DEAD PUBLISHER'S HEAD IS UNMAPPED WHERE ITS LOCK IS (#2394): another cluster's head of the same name is left mapped,
// and one whose cluster cannot be told keeps the lock.
func TestADeadPublishersHeadOfAnotherClusterIsLeftMapped(t *testing.T) {
	t.Parallel()

	const (
		dead   = "billet-import-deadhost-41-0123456789abcdef-1796000000"
		listed = `[{"id":"3","pool":"billet-images","name":"ubuntu-2404-x64","snap":"-","device":"/dev/rbd3"},` +
			`{"id":"4","pool":"billet-images","name":"ubuntu-2404-x64","snap":"-","device":"/dev/rbd4"}]`
	)

	for name, tc := range map[string]struct {
		from    map[string]string
		listed  string
		unmaps  []string
		removed bool
	}{
		"another cluster's": {from: map[string]string{"3": otherCluster, "4": fakeMonMapFSID}, unmaps: []string{"/dev/rbd4"},
			removed: true},
		"one that cannot say":    {from: map[string]string{"3": "", "4": fakeMonMapFSID}},
		"one that says nonsense": {from: map[string]string{"3": "no-fsid", "4": fakeMonMapFSID}},
		"another cluster's all":  {from: map[string]string{"3": otherCluster, "4": otherCluster}, removed: true},
		"one rbd does not list":  {from: map[string]string{"3": fakeMonMapFSID}, listed: "[]"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &importFake{lockHeld: dead, deviceList: tc.listed}
			if f.deviceList == "" {
				f.deviceList = listed
			}

			sysfs := hostTable(t, "billet-images", "ubuntu-2404-x64", tc.from)

			c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withSysfs(sysfs),
				withRunner(func(ctx context.Context, bin string, args []string) ([]byte, error) {
					if slices.Contains(args, "unmap") {
						_ = os.RemoveAll(deviceDir(sysfs, strings.TrimPrefix(args[len(args)-1], "/dev/rbd")))
					}

					return f.run(ctx, bin, args)
				}))
			if err != nil {
				t.Fatal(err)
			}

			removed, err := c.RemoveDeadPublishLock(t.Context(), dead, "", []string{"ubuntu-2404-x64"})
			if removed != tc.removed || (err == nil) != tc.removed || f.ranWith("lock", "rm") != tc.removed {
				t.Fatalf("answered %t, %v; want the lock removed %t", removed, err, tc.removed)
			}

			if got := unmapsOf(f.calls); !slices.Equal(got, tc.unmaps) {
				t.Errorf("unmapped %v, want %v", got, tc.unmaps)
			}
		})
	}
}

// A PUBLISH LOCK'S RECORD NAMES THE STORE IT WAS TAKEN IN, and a client of another answers that rather than the lock's
// absence, which would have the record forgotten and the lock held until it went stale (#2394).
func TestAPublishLockIsRemovedOnlyFromTheStoreItsRecordNames(t *testing.T) {
	t.Parallel()

	const dead = "billet-import-deadhost-41-0123456789abcdef-1796000000"

	var recorded string

	taker := importClient(t, &importFake{})
	taker.RecordPublishLocks(PublishLockRecorder{Record: func(_, store string) error {
		recorded = store

		return nil
	}})

	if _, err := taker.TakePublishLock(t.Context(), importAt); err != nil {
		t.Fatal(err)
	}

	if want := "ceph:" + fakeMonMapFSID + "/billet-images"; recorded != want {
		t.Fatalf("the lock was recorded in %q, want %q", recorded, want)
	}

	here := &importFake{lockHeld: dead}
	if removed, err := importClient(t, here).RemoveDeadPublishLock(t.Context(), dead, recorded, nil); err != nil || !removed {
		t.Errorf("in its own store: %t, %v; want it removed", removed, err)
	}

	for _, elsewhere := range []string{"ceph:" + otherCluster + "/billet-images", "ceph:" + fakeMonMapFSID + "/images-before"} {
		f := &importFake{lockHeld: dead}

		removed, err := importClient(t, f).RemoveDeadPublishLock(t.Context(), dead, elsewhere, nil)
		if removed || !errors.Is(err, ErrStoreElsewhere) || f.ranWith("lock") {
			t.Errorf("recorded in %s: %t, %v; want it refused, with no lock asked about", elsewhere, removed, err)
		}
	}
}

// THE SWEEP JUDGES ITS OWN CLUSTER'S MAPPINGS (#2394): another's volume is not unaccounted for, a name mapped from both is
// not unmapped by it, and one whose cluster cannot be told is kept and said.
func TestTheSweepLeavesAnotherClustersMappings(t *testing.T) {
	t.Parallel()

	var (
		ours   = volumeNamed(9*time.Hour, "a1")
		theirs = volumeNamed(9*time.Hour, "b2")
		both   = volumeNamed(9*time.Hour, "c3")
		untold = volumeNamed(9*time.Hour, "d4")
		mixed  = volumeNamed(9*time.Hour, "e5")
		gone   = volumeNamed(9*time.Hour, "f6")
	)

	c, rig := newMapRig(t, table(row("1", "billet-cache", ours, "-"), row("2", "billet-cache", theirs, "-"),
		row("3", "billet-cache", both, "-"), row("4", "billet-cache", both, "-"), row("5", "billet-cache", untold, "-"),
		row("6", "billet-cache", mixed, "-"), row("7", "billet-cache", mixed, "-"), row("8", "billet-cache", gone, "-"),
		row("9", "billet-cache", gone, "-")),
		naming(), nil, false)
	hostMapping(t, map[string]string{"1": fakeMonMapFSID, "2": otherCluster, "3": fakeMonMapFSID, "4": otherCluster,
		"5": "", "6": fakeMonMapFSID, "7": "", "8": fakeMonMapFSID})(c)

	var (
		report MappingReport
		err    error
	)

	for range 2 {
		report, err = c.SweepKernelMappings(t.Context())

		rig.nextPass()
	}

	if len(rig.unmaps) != 2 || !strings.HasSuffix(rig.unmaps[0], " billet-cache/"+ours) ||
		!strings.HasSuffix(rig.unmaps[1], " billet-cache/"+gone) {
		t.Errorf("unmapped %v, want %s, and %s, whose other mapping went, alone", rig.unmaps, ours, gone)
	}

	if err == nil || !strings.Contains(err.Error(), "from another cluster too") ||
		!strings.Contains(err.Error(), "which cluster rbd device 5") {
		t.Errorf("the sweep said %v, want the name mapped twice and the mapping of no known cluster", err)
	}

	states := statesOf(report)
	for id, want := range map[string]MappingState{"1 " + ours: MappingUnmapped, "2 " + theirs: MappingOther,
		"3 " + both: MappingUnknown, "4 " + both: MappingOther, "5 " + untold: MappingUnknown,
		"6 " + mixed: MappingUnknown, "7 " + mixed: MappingUnknown, "8 " + gone: MappingUnmapped} {
		device, name, _ := strings.Cut(id, " ")
		if got := states[fmt.Sprintf("/dev/rbd%s billet-cache//%s@-", device, name)]; got != want {
			t.Errorf("rbd%s is %q, want %q", device, got, want)
		}
	}
}

// A GENERATION'S LEFTOVER MAP IS LET GO OF WHERE IT IS THIS CLUSTER'S (#2394).
func TestAGenerationMapOfAnotherClusterIsLeftMapped(t *testing.T) {
	t.Parallel()

	name := fmt.Sprintf("cache-g-%d-%s", kernelMapsNow.Unix(), padNonce("e5"))

	f := newCloneFake()
	f.mapped = table(row("1", "billet-cache", name, "g1"), row("2", "billet-cache", name, "g1"))

	c := cloneClient(t, f, hostMapping(t, map[string]string{"1": otherCluster, "2": fakeMonMapFSID}))

	ctx, err := c.pinOperation(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if err := c.unmapGenerationMaps(ctx, "billet-cache"); err != nil {
		t.Fatal(err)
	}

	if got := unmapsOf(f.calls); !slices.Equal(got, []string{"/dev/rbd2"}) {
		t.Errorf("unmapped %v, want this cluster's alone", got)
	}
}

// EVERY UNMAP BY NAME REFUSES A NAME ANOTHER CLUSTER'S IMAGE IS MAPPED UNDER TOO (#2394), the same image id among them,
// which two clusters can give: a workspace's volume, a trashed one's and a fork's view that is gone from the pool.
func TestAnUnmapByNameRefusesANameAnotherClusterMaps(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		image string
		unmap func(ctx context.Context, c *Client) error
	}{
		"a workspace's volume": {testWorkspaceVolume, func(ctx context.Context, c *Client) error {
			return c.UnmapWorkspaceVolume(ctx, testWorkspaceVolume, "deploy-a")
		}},
		"a trashed workspace's": {testWorkspaceVolume, func(ctx context.Context, c *Client) error {
			ctx, err := c.pinOperation(ctx)
			if err != nil {
				return err
			}

			return c.releaseTrashedWorkspace(ctx, testWorkspaceVolume, "d1d1")
		}},
		"a fork's view": {testForkView, func(ctx context.Context, c *Client) error {
			return c.ReleaseForkView(ctx, testForkView, "deploy-a", "d1d1", testWorkspaceVolume, testView)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"),
				WithWorkspaceVolumeLock(func(context.Context, string) (func(), error) { return func() {}, nil }),
				withSysfs(hostTable(t, "billet-cache", tc.image, map[string]string{"3": otherCluster})),
				withRunner(func(_ context.Context, _ string, args []string) ([]byte, error) {
					if slices.Contains(args, "unmap") {
						t.Errorf("another cluster's mapping was let go of: %v", args)
					}

					if slices.Contains(args, "ls") {
						return []byte("[]"), nil
					}

					return nil, errors.New("exit status 2: rbd: error opening image: (2) No such file or directory")
				}))
			if err != nil {
				t.Fatal(err)
			}

			if err := tc.unmap(t.Context(), c); err == nil || !strings.Contains(err.Error(), otherCluster) {
				t.Errorf("answered %v, want it refused naming the other cluster", err)
			}
		})
	}
}

// NOR IS A NAME ANOTHER CLUSTER MAPS THAT RBD DOES NOT LIST (#2394): its listing leaves out a device it could not
// read, so the sweep and an origin's release ask the kernel's own table before each unmap.
func TestAnUnmapByNameReadsWhatRBDLeavesOut(t *testing.T) {
	t.Parallel()

	t.Run("the sweep", func(t *testing.T) {
		t.Parallel()

		volume := volumeNamed(9*time.Hour, "a1")

		c, rig := newMapRig(t, table(row("1", "billet-cache", volume, "-")), naming(), nil, false)
		withSysfs(hostTable(t, "billet-cache", volume, map[string]string{"1": fakeMonMapFSID, "2": otherCluster}))(c)

		var (
			report MappingReport
			err    error
		)

		for range 2 {
			report, err = c.SweepKernelMappings(t.Context())

			rig.nextPass()
		}

		if len(report.Mappings) != 1 || report.Mappings[0].State != MappingUnknown {
			t.Errorf("the sweep reported %+v, want the one mapping could-not-tell", report.Mappings)
		}

		if len(rig.unmaps) != 0 || err == nil || !strings.Contains(err.Error(), otherCluster) ||
			!strings.Contains(err.Error(), volume) {
			t.Errorf("unmapped %v and said %v, want none, naming the other cluster", rig.unmaps, err)
		}
	})

	t.Run("an origin's release", func(t *testing.T) {
		t.Parallel()

		f := newOriginFake(t)
		f.recorded(testOrigin)
		f.mapImage(testOrigin, true)
		addMapping(t, f.sysfs, "99", "billet-cache", testOrigin, otherCluster)

		err := originClient(t, f).ReleaseOrigin(t.Context(), testOrigin)
		if len(f.rows) != 1 || err == nil || !strings.Contains(err.Error(), otherCluster) {
			t.Errorf("the table holds %v after %v, want the origin still mapped, naming the other cluster", f.rows, err)
		}
	})

	// BOUND BY THE MAP ITSELF, whose caller may have bound nothing.
	t.Run("a failed origin map's undoing", func(t *testing.T) {
		t.Parallel()

		f := newOriginFake(t)
		f.recorded(testOrigin)
		f.mapErr, f.mapAnyway = errors.New("rbd: map failed: (110) Connection timed out"), true
		addMapping(t, f.sysfs, "99", "billet-cache", testOrigin, otherCluster)

		_, err := originClient(t, f).MapOrigin(t.Context(), testGeneration, testOrigin)
		if len(f.rows) != 1 || err == nil || !strings.Contains(err.Error(), otherCluster) {
			t.Errorf("the table holds %v after %v, want nothing unmapped, naming the other cluster", f.rows, err)
		}
	})
}

// A DEVICE THAT SAYS IT IS ANOTHER IMAGE'S BLOCKS NOTHING, whatever else of it cannot be read, and one is gone only
// from a table that is there.
func TestTheKernelsTableRefusesOnlyWhatCouldBeTheImage(t *testing.T) {
	t.Parallel()

	sysfs := hostTable(t, "billet-cache", "billet-abc", map[string]string{"1": fakeMonMapFSID})
	addMapping(t, sysfs, "2", "another-pool", "billet-abc", fakeMonMapFSID)

	if err := os.Remove(filepath.Join(deviceDir(sysfs, "2"), "image_id")); err != nil {
		t.Fatal(err)
	}

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withSysfs(sysfs))
	if err != nil {
		t.Fatal(err)
	}

	if got, err := c.kernelMappings("billet-abc"); err != nil || len(got) != 1 || got[0].id != "1" {
		t.Errorf("kernelMappings = %v, %v; want the one, whatever another pool's device leaves unread", got, err)
	}

	// ITS POOL UNREAD, its name still says it is another image's; and that unread too, it could be this one.
	addMapping(t, sysfs, "2", "billet-cache", "another", fakeMonMapFSID)

	if err := os.Remove(filepath.Join(deviceDir(sysfs, "2"), "pool")); err != nil {
		t.Fatal(err)
	}

	if got, err := c.kernelMappings("billet-abc"); err != nil || len(got) != 1 {
		t.Errorf("kernelMappings = %v, %v; want the one, the other's name telling it apart", got, err)
	}

	addMapping(t, sysfs, "2", "billet-cache", "billet-abc", fakeMonMapFSID)

	if err := os.Remove(filepath.Join(deviceDir(sysfs, "2"), "pool")); err != nil {
		t.Fatal(err)
	}

	if got, err := c.kernelMappings("billet-abc"); err == nil || !strings.Contains(err.Error(), `device "2"`) {
		t.Errorf("kernelMappings = %v, %v; want one that could be the image's refused", got, err)
	}

	table := filepath.Dir(deviceDir(sysfs, "1"))
	if !deviceGone(table, "7", os.ErrNotExist) || deviceGone(table, "1", os.ErrNotExist) ||
		deviceGone(filepath.Join(sysfs, "none"), "7", os.ErrNotExist) {
		t.Error("a device is gone when its table is there without it, and only then")
	}
}
