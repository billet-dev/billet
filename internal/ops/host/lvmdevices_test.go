package host

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fakeLVM answers lvmconfig and lvm as lvm2 2.03.31 did on 2026-12-09 for the questions billet
// asks: pvs with --devicesfile "" sees every PV the global filter lets through, pvs naming a
// file or under use_devicesfile = 1 sees what that file lists (a listed device bypassing the
// filter), and lvmdevices --adddev adds a PV's UUID to the named or configured file, creating
// it. A file's listing is held here; its presence is the file on disk, as LVM's is.
type fakeLVM struct {
	t   *testing.T
	dir string // the LVM system directory

	mu       sync.Mutex
	use      bool
	name     string              // devicesfile
	pvs      []lvmPV             // every PV the global filter lets pvs see
	filtered []lvmPV             // PVs the global filter hides (an RBD device's)
	files    map[string][]string // each devices file's listed UUIDs
	calls    []string
	// failPVs answers every pvs with this exit and stderr.
	failPVs int
	// dropAdds answers lvmdevices --adddev with success and lists nothing.
	dropAdds bool
}

func newFakeLVM(t *testing.T) *fakeLVM {
	t.Helper()

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "devices"), 0o755); err != nil {
		t.Fatal(err)
	}

	return &fakeLVM{t: t, dir: dir, files: map[string][]string{}}
}

func (f *fakeLVM) config(_ context.Context, args ...string) (string, string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, "lvmconfig "+strings.Join(args, " "))

	if strings.Join(args, " ") != "--typeconfig full devices/use_devicesfile devices/devicesfile" {
		f.t.Errorf("lvmconfig asked %v", args)

		return "", "", 1, nil
	}

	use := "0"
	if f.use {
		use = "1"
	}

	return fmt.Sprintf("use_devicesfile=%s\ndevicesfile=%q\n", use, f.name), "", 0, nil
}

func (f *fakeLVM) configured() string {
	if f.name == "" {
		return "system.devices"
	}

	return f.name
}

// listing is what a devices file lists, read only while the file is on disk.
func (f *fakeLVM) listing(name string) ([]lvmPV, bool) {
	if _, err := os.Lstat(filepath.Join(f.dir, "devices", name)); err != nil {
		return nil, false
	}

	var out []lvmPV
	for _, pv := range append(slices.Clone(f.pvs), f.filtered...) {
		if slices.Contains(f.files[name], pv.uuid) {
			out = append(out, pv)
		}
	}

	return out, true
}

func (f *fakeLVM) lvm(_ context.Context, args ...string) (string, string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	call := strings.Join(args, " ")
	f.calls = append(f.calls, "lvm "+call)

	switch args[0] {
	case "pvs":
		if f.failPVs != 0 {
			return "", "  Device scan failed.\n", f.failPVs, nil
		}

		var seen []lvmPV

		switch i := slices.Index(args, "--devicesfile"); {
		case i >= 0 && args[i+1] == "":
			seen = f.pvs
		case i >= 0:
			seen, _ = f.listing(args[i+1])
		case f.use:
			listed, ok := f.listing(f.configured())
			if ok {
				seen = listed
			} else {
				seen = f.pvs
			}
		default:
			seen = f.pvs
		}

		var out strings.Builder
		for _, pv := range seen {
			fmt.Fprintf(&out, "  %s|%s\n", pv.name, pv.uuid)
		}

		return out.String(), "", 0, nil
	case "lvmdevices":
		name := f.configured()
		if i := slices.Index(args, "--devicesfile"); i >= 0 {
			name = args[i+1]
		}

		i := slices.Index(args, "--adddev")
		if i < 0 {
			f.t.Errorf("lvm asked %v", args)

			return "", "", 1, nil
		}

		pv := slices.IndexFunc(append(slices.Clone(f.pvs), f.filtered...), func(pv lvmPV) bool {
			return pv.name == args[i+1]
		})
		if pv < 0 {
			return "", "  Device " + args[i+1] + " not found.\n", 5, nil
		}

		path := filepath.Join(f.dir, "devices", name)
		if _, err := os.Lstat(path); err != nil {
			f.files[name] = nil
			if err := os.WriteFile(path, []byte("VERSION=1.1.1\n"), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}

		if !f.dropAdds {
			f.files[name] = append(f.files[name], append(slices.Clone(f.pvs), f.filtered...)[pv].uuid)
		}

		return "", "", 0, nil
	}

	f.t.Errorf("lvm asked %v", args)

	return "", "", 1, nil
}

// callsWhileOff is every lvm command that named no devices file: run while use_devicesfile is 0,
// such a command retires the file the configuration names.
func (f *fakeLVM) callsWhileOff() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []string
	for _, call := range f.calls {
		if strings.HasPrefix(call, "lvm ") && !strings.Contains(call, "--devicesfile") {
			out = append(out, call)
		}
	}

	return out
}

// lvmDisks plants block devices under a temporary /dev and sysfs, each named as the kernel
// names it, and the PVs pvs would name on them.
type lvmDisks struct {
	t        *testing.T
	dev, sys string
}

func newLVMDisks(t *testing.T) lvmDisks {
	t.Helper()

	root := t.TempDir()
	d := lvmDisks{t: t, dev: filepath.Join(root, "dev"), sys: filepath.Join(root, "sys")}
	for _, dir := range []string{d.dev, d.sys, filepath.Join(d.dev, "mapper")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	return d
}

func (d lvmDisks) write(path, body string) {
	d.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		d.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		d.t.Fatal(err)
	}
}

// disk is a whole drive of the host's, kname as the kernel names it.
func (d lvmDisks) disk(kname string) string {
	d.write(filepath.Join(d.sys, kname, "size"), "1\n")
	d.write(filepath.Join(d.dev, kname), "")

	return filepath.Join(d.dev, kname)
}

// billetDM is a device-mapper device billet named, reached as pvs names it, /dev/mapper/<name>.
func (d lvmDisks) billetDM(n, name string) string {
	d.write(filepath.Join(d.sys, "dm-"+n, "dm", "name"), name+"\n")
	d.write(filepath.Join(d.dev, "dm-"+n), "")
	link := filepath.Join(d.dev, "mapper", name)
	if err := os.Symlink("../dm-"+n, link); err != nil {
		d.t.Fatal(err)
	}

	return link
}

// partition is a partition of disk whose kernel PARTNAME is partname.
func (d lvmDisks) partition(disk, part, partname string) string {
	d.write(filepath.Join(d.sys, disk, part, "partition"), "1\n")
	d.write(filepath.Join(d.sys, disk, part, "uevent"), "DEVTYPE=partition\nPARTNAME="+partname+"\n")
	if err := os.Symlink(disk+"/"+part, filepath.Join(d.sys, part)); err != nil {
		d.t.Fatal(err)
	}
	d.write(filepath.Join(d.dev, part), "")

	return filepath.Join(d.dev, part)
}

func (d lvmDisks) rbd(n string) string {
	d.write(filepath.Join(d.sys, "rbd"+n, "size"), "1\n")
	d.write(filepath.Join(d.dev, "rbd"+n), "")

	return filepath.Join(d.dev, "rbd"+n)
}

func (f *fakeLVM) host(d lvmDisks) lvmHost {
	return lvmHost{systemDir: f.dir, sysBlock: d.sys, config: f.config, lvm: f.lvm}
}

// A Ceph host: two OSD drives, the pool's data partition, a job's root disk and an RBD device,
// the last three holding a PV a guest wrote.
type cephHostPVs struct {
	osd0, osd1, data, root, rbd lvmPV
}

func plantCephHost(f *fakeLVM, d lvmDisks) cephHostPVs {
	d.disk("nvme2n1")

	pvs := cephHostPVs{
		osd0: lvmPV{name: d.disk("nvme0n1"), uuid: "osd0-uuid"},
		osd1: lvmPV{name: d.disk("nvme3n1"), uuid: "osd1-uuid"},
		data: lvmPV{name: d.partition("nvme2n1", "nvme2n1p2", "billet-thin-data"), uuid: "guest-data-uuid"},
		root: lvmPV{name: d.billetDM("4", "billet-job-1"), uuid: "guest-root-uuid"},
		rbd:  lvmPV{name: d.rbd("0"), uuid: "guest-rbd-uuid"},
	}
	f.pvs = []lvmPV{pvs.osd0, pvs.osd1, pvs.data, pvs.root}
	f.filtered = []lvmPV{pvs.rbd}

	return pvs
}

// BUILT FROM THE HOST'S OWN PVs ALONE, while LVM reads no devices file and without one LVM
// command that would retire the file its configuration names (#1760): the OSDs are listed, the
// PVs a guest wrote into the pool's data partition and a job's root are not, and the file is
// proved by LVM reading it back.
func TestTheDevicesFileIsBuiltFromTheHostsOwnPVs(t *testing.T) {
	t.Parallel()

	f, d := newFakeLVM(t), newLVMDisks(t)
	pvs := plantCephHost(f, d)

	env, out := guestDisksEnv()
	if err := nodeLVMDevicesBuild(context.Background(), env, nil, f.host(d)); err != nil {
		t.Fatal(err)
	}

	listed, ok := f.listing(billetDevicesFile)
	if !ok {
		t.Fatalf("no %s was written", billetDevicesFile)
	}
	if got := pvNames(listed); got != pvNames([]lvmPV{pvs.osd0, pvs.osd1}) {
		t.Fatalf("%s lists %s, want the two OSDs alone", billetDevicesFile, got)
	}
	if off := f.callsWhileOff(); len(off) > 0 {
		t.Fatalf("ran LVM without naming a devices file while use_devicesfile was 0: %v", off)
	}
	if !strings.Contains(out.String(), "lists this host's 2 PVs") || !strings.Contains(out.String(), "none of the 2 on guests' disks") {
		t.Fatalf("the build said %q", out.String())
	}
}

// WHAT A FILE LVM DOES NOT READ LISTS WAS NEVER PROVED, so a build replaces it rather than add
// to it: a stale billet.devices naming a guest's PV is gone after it.
func TestABuildReplacesAStaleDevicesFile(t *testing.T) {
	t.Parallel()

	f, d := newFakeLVM(t), newLVMDisks(t)
	pvs := plantCephHost(f, d)

	if err := os.WriteFile(filepath.Join(f.dir, "devices", billetDevicesFile), []byte("stale\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.files[billetDevicesFile] = []string{pvs.root.uuid}

	env, _ := guestDisksEnv()
	if err := nodeLVMDevicesBuild(context.Background(), env, nil, f.host(d)); err != nil {
		t.Fatal(err)
	}

	listed, _ := f.listing(billetDevicesFile)
	if got := pvNames(listed); got != pvNames([]lvmPV{pvs.osd0, pvs.osd1}) {
		t.Fatalf("%s lists %s after the build, want the two OSDs alone", billetDevicesFile, got)
	}
}

// A HOST WITH NO PV GETS AN EMPTY FILE: without one, use_devicesfile = 1 reads every device, and
// the first pvcreate would make a file listing its own PV alone.
func TestABuildOnAHostWithNoPVWritesAnEmptyFile(t *testing.T) {
	t.Parallel()

	f, d := newFakeLVM(t), newLVMDisks(t)
	f.pvs = []lvmPV{{name: d.billetDM("1", "billet-job-2"), uuid: "guest-uuid"}}

	env, _ := guestDisksEnv()
	if err := nodeLVMDevicesBuild(context.Background(), env, nil, f.host(d)); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(filepath.Join(f.dir, "devices", billetDevicesFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(body) != 0 {
		t.Fatalf("%s holds %q, want nothing", billetDevicesFile, body)
	}
}

// A BUILD NEVER TOUCHES A FILE LVM READS, its own or another's, and never builds from a reading
// it could not make.
func TestABuildRefusesWhereLVMReadsADevicesFileOrCannotBeRead(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		use      bool
		file     string
		failPVs  int
		dropAdds bool
		want     string
	}{
		"billet's, already read": {use: true, file: billetDevicesFile, want: "LVM already reads billet.devices"},
		"the operator's":         {use: true, file: "", want: "LVM uses the devices file system.devices, which is not billet's"},
		"pvs failing":            {failPVs: 5, want: "could not read this host's PVs"},
		// lvmdevices answering success for a PV its file then does not list.
		"a read-back short of the host": {dropAdds: true,
			want: "billet.devices read back lists 0 PVs where this host has 2 (missing: "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, d := newFakeLVM(t), newLVMDisks(t)
			plantCephHost(f, d)
			f.use, f.name, f.failPVs, f.dropAdds = tc.use, tc.file, tc.failPVs, tc.dropAdds

			env, _ := guestDisksEnv()
			err := nodeLVMDevicesBuild(context.Background(), env, nil, f.host(d))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error saying %q", err, tc.want)
			}
			if listed, _ := f.listing(billetDevicesFile); len(listed) > 0 {
				t.Fatalf("a refused build left %s listing %s", billetDevicesFile, pvNames(listed))
			}
		})
	}
}

// A RECONCILE ADDS A HOST PV THE FILE LACKS: one made under the old setting before the switch,
// which LVM would not activate at the next boot (measured 2026-12-09: unlisted after the
// switch, listed after lvmdevices --adddev).
func TestAReconcileAddsAHostPVTheFileLacks(t *testing.T) {
	t.Parallel()

	f, d := newFakeLVM(t), newLVMDisks(t)
	pvs := plantCephHost(f, d)
	f.use, f.name = true, billetDevicesFile
	if err := os.WriteFile(filepath.Join(f.dir, "devices", billetDevicesFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.files[billetDevicesFile] = []string{pvs.osd0.uuid}

	env, out := guestDisksEnv()
	if err := nodeLVMDevicesReconcile(context.Background(), env, nil, f.host(d)); err != nil {
		t.Fatal(err)
	}

	listed, _ := f.listing(billetDevicesFile)
	if got := pvNames(listed); got != pvNames([]lvmPV{pvs.osd0, pvs.osd1}) {
		t.Fatalf("%s lists %s after the reconcile, want both OSDs", billetDevicesFile, got)
	}
	if !strings.Contains(out.String(), "; 1 added)") {
		t.Fatalf("the reconcile said %q, which the role reads for whether it changed anything", out.String())
	}

	// AND A SECOND ONE ADDS NOTHING, which the role reads as unchanged.
	env, out = guestDisksEnv()
	if err := nodeLVMDevicesReconcile(context.Background(), env, nil, f.host(d)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "; 0 added)") {
		t.Fatalf("a second reconcile said %q", out.String())
	}
}

// A RECONCILE REFUSES, CHANGING NOTHING, a file that lists a PV on a guest's disk (an RBD
// device's included, which the global filter hides from every other reading), a file that is
// gone (naming the retired one), and LVM not reading billet's file at all.
func TestAReconcileRefusesWhatItCannotHold(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		plant func(f *fakeLVM, pvs cephHostPVs)
		want  string
	}{
		"a guest's root listed": {
			plant: func(f *fakeLVM, pvs cephHostPVs) {
				f.files[billetDevicesFile] = []string{pvs.osd0.uuid, pvs.osd1.uuid, pvs.root.uuid}
			},
			want: "/dev/mapper/billet-job-1 (guest-root-uuid), on guests' disks",
		},
		"an RBD device listed": {
			plant: func(f *fakeLVM, pvs cephHostPVs) {
				f.files[billetDevicesFile] = []string{pvs.osd0.uuid, pvs.osd1.uuid, pvs.rbd.uuid}
			},
			want: "rbd0 (guest-rbd-uuid), on guests' disks",
		},
		"the file retired": {
			plant: func(f *fakeLVM, _ cephHostPVs) {
				path := filepath.Join(f.dir, "devices", billetDevicesFile)
				if err := os.Rename(path, path+"-unused.20261209.063728"); err != nil {
					f.t.Fatal(err)
				}
			},
			want: "billet.devices is gone, so LVM reads every device; it was retired as",
		},
		"LVM reading another file": {
			plant: func(f *fakeLVM, _ cephHostPVs) { f.name = "" },
			want:  `LVM does not read billet.devices (use_devicesfile=true, devicesfile "")`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, d := newFakeLVM(t), newLVMDisks(t)
			pvs := plantCephHost(f, d)
			f.use, f.name = true, billetDevicesFile
			if err := os.WriteFile(filepath.Join(f.dir, "devices", billetDevicesFile), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			f.files[billetDevicesFile] = []string{pvs.osd0.uuid, pvs.osd1.uuid}
			tc.plant(f, pvs)
			before := slices.Clone(f.files[billetDevicesFile])

			env, _ := guestDisksEnv()
			err := nodeLVMDevicesReconcile(context.Background(), env, nil, f.host(d))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error saying %q", err, tc.want)
			}
			if !slices.Equal(before, f.files[billetDevicesFile]) {
				t.Fatalf("a refused reconcile changed the file: %v, then %v", before, f.files[billetDevicesFile])
			}
		})
	}
}

// BILLET CHECK JUDGES THE DEVICES FILE LVM USES (#1760): none is the note it always was; one
// gone, one listing a guest's PV and one missing a host PV each fail, naming it; one it cannot
// read is could-not-tell, and fails nothing.
func TestBilletCheckJudgesLVMsDevicesFile(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		use     bool
		listed  func(pvs cephHostPVs) []string
		remove  bool
		failPVs int
		say     string
		fail    string
	}{
		"no devices file": {say: "note: LVM uses no devices file, so this host's LVM, asked directly, still reads"},
		"the host's PVs alone": {use: true, listed: func(p cephHostPVs) []string { return []string{p.osd0.uuid, p.osd1.uuid} },
			say: "lists this host's 2 PVs and none of the 2 on guests' disks"},
		"an OSD missing": {use: true, listed: func(p cephHostPVs) []string { return []string{p.osd0.uuid} },
			fail: "/dev/nvme3n1 (osd1-uuid), on this host's own devices, so LVM will not activate it"},
		"a guest's PV listed": {use: true,
			listed: func(p cephHostPVs) []string { return []string{p.osd0.uuid, p.osd1.uuid, p.data.uuid} },
			fail:   "guest-data-uuid), on guests' disks"},
		"the file gone": {use: true, remove: true, fail: "billet.devices is gone, so LVM reads every device"},
		"pvs failing": {use: true, listed: func(p cephHostPVs) []string { return []string{p.osd0.uuid, p.osd1.uuid} },
			failPVs: 5, say: "could not tell which PVs LVM's devices file"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, d := newFakeLVM(t), newLVMDisks(t)
			pvs := plantCephHost(f, d)
			f.use, f.failPVs = tc.use, tc.failPVs
			if tc.use {
				f.name = billetDevicesFile
				if !tc.remove {
					if err := os.WriteFile(filepath.Join(f.dir, "devices", billetDevicesFile), nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if tc.listed != nil {
					f.files[billetDevicesFile] = tc.listed(pvs)
				}
			}

			env, out := guestDisksEnv()
			err := checkLVMDevices(context.Background(), env, f.host(d))

			switch {
			case tc.fail != "" && (err == nil || !strings.Contains(err.Error(), tc.fail)):
				t.Fatalf("got %v, want a failure saying %q", err, tc.fail)
			case tc.fail == "" && err != nil:
				t.Fatalf("failed: %v", err)
			case tc.say != "" && !strings.Contains(out.String(), tc.say):
				t.Fatalf("said %q, want %q", out.String(), tc.say)
			}
			if !tc.use {
				if off := f.callsWhileOff(); len(off) > 0 {
					t.Fatalf("the check ran LVM under use_devicesfile=0: %v", off)
				}
			}
		})
	}
}

// THE CHECK FAILS ON IT, EXCEPT IN THE UPGRADE'S PROBE, where every guest-disks failure is said
// and fails nothing, since a rollout replaces the binary alone.
func TestTheGuestDisksCheckCarriesTheDevicesFilesVerdict(t *testing.T) {
	t.Parallel()

	for _, maintenance := range []bool{false, true} {
		g := newGuestDisksFixture(t)
		g.shipped()

		f, d := newFakeLVM(t), newLVMDisks(t)
		pvs := plantCephHost(f, d)
		f.use, f.name = true, billetDevicesFile
		if err := os.WriteFile(filepath.Join(f.dir, "devices", billetDevicesFile), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		f.files[billetDevicesFile] = []string{pvs.osd0.uuid}

		lvm := f.host(d)
		g.h.lvm = &lvm

		out, err := g.check(maintenance)

		switch {
		case !maintenance && (err == nil || !strings.Contains(err.Error(), "does not list")):
			t.Fatalf("got %v, want the check to fail on the OSD the file does not list", err)
		case maintenance && err != nil:
			t.Fatalf("the upgrade's probe failed: %v", err)
		case maintenance && !strings.Contains(out, "NOT KEPT") && !strings.Contains(out, "does not list"):
			t.Fatalf("the upgrade's probe said %q, want the missing OSD said", out)
		}
	}
}

// A PV LABEL IS CONTENT A GUEST WRITES, so the pool's data partition holds a guest's PV, while
// a link named by the host drive's GPT does not lead to a guest's disk.
func TestThePoolsDataPartitionIsAGuestsDiskOnlyForWhatItsBlocksSay(t *testing.T) {
	t.Parallel()

	d := newLVMDisks(t)
	d.disk("nvme2n1")
	d.partition("nvme2n1", "nvme2n1p2", "billet-thin-data")

	for fromContent, want := range map[bool]bool{true: true, false: false} {
		got, err := guestDisk(d.sys, "", "nvme2n1p2", fromContent)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("guestDisk(fromContent %t) = %t, want %t", fromContent, got, want)
		}
	}
}
