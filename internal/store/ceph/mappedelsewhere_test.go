package ceph

import (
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

	sysfs := t.TempDir()

	for id, fsid := range from {
		dir := filepath.Join(sysfs, "bus", "rbd", "devices", id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}

		if fsid == "" {
			continue
		}

		if err := os.WriteFile(filepath.Join(dir, "cluster_fsid"), []byte(fsid+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return withSysfs(sysfs)
}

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
		unmaps  []string
		removed bool
	}{
		"another cluster's":     {map[string]string{"3": otherCluster, "4": fakeMonMapFSID}, []string{"/dev/rbd4"}, true},
		"one that cannot say":   {map[string]string{"3": "", "4": fakeMonMapFSID}, nil, false},
		"another cluster's all": {map[string]string{"3": otherCluster, "4": otherCluster}, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &importFake{lockHeld: dead, deviceList: listed}

			c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(f.run),
				hostMapping(t, tc.from))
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
	)

	c, rig := newMapRig(t, table(row("1", "billet-cache", ours, "-"), row("2", "billet-cache", theirs, "-"),
		row("3", "billet-cache", both, "-"), row("4", "billet-cache", both, "-"), row("5", "billet-cache", untold, "-")),
		naming(), nil, false)
	hostMapping(t, map[string]string{"1": fakeMonMapFSID, "2": otherCluster, "3": fakeMonMapFSID, "4": otherCluster,
		"5": ""})(c)

	var (
		report MappingReport
		err    error
	)

	for range 2 {
		report, err = c.SweepKernelMappings(t.Context())

		rig.nextPass()
	}

	if len(rig.unmaps) != 1 || !strings.HasSuffix(rig.unmaps[0], " billet-cache/"+ours) {
		t.Errorf("unmapped %v, want %s alone", rig.unmaps, ours)
	}

	if err == nil || !strings.Contains(err.Error(), "from another cluster too") ||
		!strings.Contains(err.Error(), "which cluster rbd device 5") {
		t.Errorf("the sweep said %v, want the name mapped twice and the mapping of no known cluster", err)
	}

	states := statesOf(report)
	for id, want := range map[string]MappingState{"1 " + ours: MappingUnmapped, "2 " + theirs: MappingOther,
		"3 " + both: MappingUnknown, "4 " + both: MappingOther, "5 " + untold: MappingUnknown} {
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
