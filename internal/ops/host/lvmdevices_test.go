package host

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/store/ebss3"
)

// fakeLVM answers lvmconfig and lvm as lvm2 2.03.31 did on 2026-12-09 for the questions billet
// asks: pvs with --devicesfile "" sees every PV the global filter lets through, or with
// --devices only those on the devices named; pvs naming a file or under use_devicesfile = 1
// sees what that file lists (a listed device bypassing the filter); lvmdevices --adddev adds a
// PV's UUID to the named or configured file, creating it; and any lvm command naming no devices
// file while use_devicesfile is 0 renames the file the configuration names to
// <name>-unused.<date>, as 2.03.31 does. A file's listing is held here; its presence is the
// file on disk, as LVM's is.
type fakeLVM struct {
	t   *testing.T
	dir string // the LVM system directory

	mu       sync.Mutex
	use      bool
	name     string              // devicesfile
	pvs      []lvmPV             // every PV the global filter lets pvs see
	filtered []lvmPV             // PVs the global filter hides (an RBD device's)
	files    map[string][]string // each devices file's entries: a device's path, or a PV's UUID
	calls    []string
	// retired are the lvm commands that renamed a devices file; scannedGuests those that read
	// a guest's device, or every device.
	retired, scannedGuests []string
	// failPVs answers every pvs with this exit and stderr.
	failPVs int
	// dropAdds answers lvmdevices --adddev with success and lists nothing.
	dropAdds bool
	// failAdds answers lvmdevices --adddev with exit 5 and lists nothing.
	failAdds bool
	// failList answers a listing lvmdevices with exit 5.
	failList bool
	// afterScan runs once a scan naming --devices has read them, as a job starting then would.
	afterScan func()
	// configAnswer, when set, is lvmconfig's whole answer: its output, its stderr, its exit.
	configAnswer *[3]string
}

func newFakeLVM(t *testing.T) *fakeLVM {
	t.Helper()

	// NO devices DIRECTORY: the build makes it, as a host with lvm2 installed and no devices
	// file ever written may lack it.
	return &fakeLVM{t: t, dir: t.TempDir(), files: map[string][]string{}}
}

// plantFile writes a devices file as a test finds it, root's and 0600 as LVM leaves one.
func (f *fakeLVM) plantFile(name, body string) {
	f.t.Helper()

	if err := os.MkdirAll(filepath.Join(f.dir, "devices"), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "devices", name), []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeLVM) config(_ context.Context, args ...string) (string, string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, "lvmconfig "+strings.Join(args, " "))

	if strings.Join(args, " ") != "--typeconfig full devices/use_devicesfile devices/devicesfile" {
		f.t.Errorf("lvmconfig asked %v", args)

		return "", "", 1, nil
	}

	if a := f.configAnswer; a != nil {
		exit := 0
		if a[2] != "" {
			exit = 4
		}

		return a[0], a[1], exit, nil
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

	// AN ENTRY NAMES A DEVICE, as LVM's does (its IDTYPE and IDNAME): one --adddev wrote is the
	// PV's device; a test planting a file names a PV by its UUID.
	var out []lvmPV
	for _, pv := range append(slices.Clone(f.pvs), f.filtered...) {
		if slices.Contains(f.files[name], pv.name) || slices.Contains(f.files[name], pv.uuid) {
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

	if !f.use && !slices.Contains(args, "--devicesfile") {
		path := filepath.Join(f.dir, "devices", f.configured())
		if _, err := os.Lstat(path); err == nil {
			if err := os.Rename(path, path+"-unused.20261209.063728"); err != nil {
				f.t.Fatal(err)
			}
			f.retired = append(f.retired, call)
		}
	}

	switch args[0] {
	case "pvs":
		if want := "pvs --readonly --foreign --noheadings --separator | --options pv_name,pv_uuid"; !strings.HasPrefix(call, want) {
			f.t.Errorf("pvs asked %q, want it to begin %q", call, want)
		}
		if f.failPVs != 0 {
			return "", "  Device scan failed.\n", f.failPVs, nil
		}

		var seen []lvmPV

		switch i := slices.Index(args, "--devicesfile"); {
		case i >= 0 && args[i+1] == "":
			seen = f.pvs
			if d := slices.Index(args, "--devices"); d >= 0 {
				seen = f.onDevices(strings.Split(args[d+1], ","), call)
				if f.afterScan != nil {
					f.afterScan()
				}
			} else {
				f.scannedGuests = append(f.scannedGuests, call)
			}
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

		// ONE DEVICE A UUID, as pvs shows it, the dm device preferred (2.03.31: "prefers device
		// /dev/mapper/... because device is in dm subsystem"), which the later planted is here.
		byUUID := map[string]int{}
		var shown []lvmPV
		for _, pv := range seen {
			if i, ok := byUUID[pv.uuid]; ok {
				shown[i] = pv

				continue
			}
			byUUID[pv.uuid] = len(shown)
			shown = append(shown, pv)
		}

		var out strings.Builder
		for _, pv := range shown {
			fmt.Fprintf(&out, "  %s|%s\n", pv.name, pv.uuid)
		}

		return out.String(), "", 0, nil
	case "lvmdevices":
		if f.failAdds {
			return "", "  Failed to write devices file.\n", 5, nil
		}

		name := f.configured()
		if i := slices.Index(args, "--devicesfile"); i >= 0 {
			name = args[i+1]
		}

		i := slices.Index(args, "--adddev")
		if i < 0 && len(args) == 3 && args[1] == "--devicesfile" {
			out, stderr, exit := f.list(name)

			return out, stderr, exit, nil
		}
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
			f.files[name] = append(f.files[name], append(slices.Clone(f.pvs), f.filtered...)[pv].name)
		}

		return "", "", 0, nil
	}

	f.t.Errorf("lvm asked %v", args)

	return "", "", 1, nil
}

// list answers a listing lvmdevices of the file name as lvm2 does (2.03.16 and 2.03.31,
// 2026-12-11): a line on standard output for each entry, `Device none` for one whose device is
// not here, which a test plants as an entry no PV is.
func (f *fakeLVM) list(name string) (string, string, int) {
	if f.failList {
		return "", "  Failed to read devices file.\n", 5
	}

	var out strings.Builder

	for _, entry := range f.files[name] {
		pv := slices.IndexFunc(append(slices.Clone(f.pvs), f.filtered...), func(pv lvmPV) bool {
			return pv.name == entry || pv.uuid == entry
		})
		if pv < 0 {
			fmt.Fprintf(&out, "  Device none IDTYPE=sys_wwid IDNAME=%s DEVNAME=/dev/gone PVID=%s\n", entry, entry)

			continue
		}

		found := append(slices.Clone(f.pvs), f.filtered...)[pv]
		fmt.Fprintf(&out, "  Device %s IDTYPE=devname IDNAME=%s DEVNAME=%s PVID=%s\n", found.name, found.name,
			found.name, found.uuid)
	}

	return out.String(), "", 0
}

// onDevices is each PV on one of devices, as --devices names them; a guest's PV on one is a
// guest's device scanned, recorded against call.
func (f *fakeLVM) onDevices(devices []string, call string) []lvmPV {
	var out []lvmPV

	for _, pv := range f.pvs {
		resolved, err := filepath.EvalSymlinks(pv.name)
		if err != nil {
			f.t.Fatal(err)
		}

		if slices.ContainsFunc(devices, func(device string) bool {
			named, err := filepath.EvalSymlinks(device)

			return err == nil && named == resolved
		}) {
			out = append(out, pv)
			if strings.HasPrefix(pv.uuid, "guest-") {
				f.scannedGuests = append(f.scannedGuests, call)
			}
		}
	}

	return out
}

// misread is what the fake saw billet do that LVM would make it pay for: a command that retired
// a devices file, or a scan that read a guest's device.
func (f *fakeLVM) misread() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append(slices.Clone(f.retired), f.scannedGuests...)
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
	d.write(filepath.Join(d.sys, "dm-"+n, "size"), "1\n")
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
	d.write(filepath.Join(d.sys, disk, part, "size"), "1\n")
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
	return lvmHost{systemDir: f.dir, devDir: d.dev, sysBlock: d.sys, config: f.config, lvm: f.lvm}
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

	// AN OSD'S PV IS HELD, by its ceph LV (a dm device LVM named, with LVM's uuid), and a host
	// PV may be a member of an md array: neither holder is billet's.
	d.write(filepath.Join(d.sys, "dm-20", "dm", "name"), "ceph--5e1f-osd--block--a2c4\n")
	d.write(filepath.Join(d.sys, "dm-20", "dm", "uuid"), "LVM-x8Yq\n")
	d.write(filepath.Join(d.sys, "nvme0n1", "holders", "dm-20"), "")
	d.write(filepath.Join(d.sys, "nvme3n1", "holders", "md0"), "")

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
	if err := nodeLVMDevicesBuild(t.Context(), env, nil, f.host(d)); err != nil {
		t.Fatal(err)
	}

	listed, ok := f.listing(billetDevicesFile)
	if !ok {
		t.Fatalf("no %s was written", billetDevicesFile)
	}
	if got := pvNames(listed); got != pvNames([]lvmPV{pvs.osd0, pvs.osd1}) {
		t.Fatalf("%s lists %s, want the two OSDs alone", billetDevicesFile, got)
	}
	if misread := f.misread(); len(misread) > 0 {
		t.Fatalf("retired a devices file or scanned a guest's disk: %v", misread)
	}
	if !strings.Contains(out.String(), "lists this host's 2 PVs") || !strings.Contains(out.String(), "none on guests' disks") {
		t.Fatalf("the build said %q", out.String())
	}
}

// WHAT A FILE LVM DOES NOT READ LISTS WAS NEVER PROVED, so a build replaces it rather than add
// to it: a stale billet.devices naming a guest's PV is gone after it.
func TestABuildReplacesAStaleDevicesFile(t *testing.T) {
	t.Parallel()

	f, d := newFakeLVM(t), newLVMDisks(t)
	pvs := plantCephHost(f, d)

	f.plantFile(billetDevicesFile, "stale\n")
	f.files[billetDevicesFile] = []string{pvs.root.uuid}

	env, _ := guestDisksEnv()
	if err := nodeLVMDevicesBuild(t.Context(), env, nil, f.host(d)); err != nil {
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
	if err := nodeLVMDevicesBuild(t.Context(), env, nil, f.host(d)); err != nil {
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
		unjudged bool
		want     string
	}{
		"billet's, already read": {use: true, file: billetDevicesFile, want: "LVM already reads billet.devices"},
		"the operator's":         {use: true, file: "", want: "LVM uses the devices file system.devices, which is not billet's"},
		"pvs failing":            {failPVs: 5, want: "could not read this host's PVs"},
		// A DEVICE THE KERNEL LISTS THAT CANNOT BE JUDGED is never taken for the host's: a dm
		// device whose name cannot be read refuses the build.
		"a device that cannot be judged": {unjudged: true, want: "could not read this host's PVs: dm-9"},
		// lvmdevices answering success for a PV its file then does not list.
		"a read-back short of the host": {dropAdds: true,
			want: "billet.devices read back lists 0 PVs where this host has 2 (missing: "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, d := newFakeLVM(t), newLVMDisks(t)
			pvs := plantCephHost(f, d)
			f.use, f.name, f.failPVs, f.dropAdds = tc.use, tc.file, tc.failPVs, tc.dropAdds
			if tc.unjudged {
				d.write(filepath.Join(d.sys, "dm-9", "size"), "1\n")
			}

			// THE FILE LVM READS, where it reads one, is left exactly as it was.
			if tc.use {
				f.plantFile(f.configured(), "")
				f.files[f.configured()] = []string{pvs.osd0.uuid}
			}

			env, _ := guestDisksEnv()
			err := nodeLVMDevicesBuild(t.Context(), env, nil, f.host(d))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error saying %q", err, tc.want)
			}

			switch listed, there := f.listing(f.configured()); {
			case tc.use && (!there || pvNames(listed) != pvNames([]lvmPV{pvs.osd0})):
				t.Fatalf("a refused build changed %s, which LVM reads: %s (there: %t)", f.configured(),
					pvNames(listed), there)
			case !tc.use && tc.file == "" && !tc.dropAdds && there:
				t.Fatalf("a refused build wrote %s", f.configured())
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
	f.plantFile(billetDevicesFile, "")
	f.files[billetDevicesFile] = []string{pvs.osd0.uuid}

	env, out := guestDisksEnv()
	if err := nodeLVMDevicesReconcile(t.Context(), env, nil, f.host(d)); err != nil {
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
	if err := nodeLVMDevicesReconcile(t.Context(), env, nil, f.host(d)); err != nil {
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
		// status is what billet exits with: exitLVMDevicesUnsafe alone takes the setting out.
		status int
		// unjudged plants a listed PV on a dm device whose name cannot be read.
		unjudged bool
		// addsOSD1 says the refusal came after the host's missing PV was added, as it must.
		addsOSD1 bool
	}{
		"a guest's root listed": {
			plant: func(f *fakeLVM, pvs cephHostPVs) {
				f.files[billetDevicesFile] = []string{pvs.osd0.uuid, pvs.root.uuid}
			},
			want:     "/dev/mapper/billet-job-1 (guest-root-uuid), on guests' disks",
			status:   1,
			addsOSD1: true,
		},
		"an RBD device listed": {
			plant: func(f *fakeLVM, pvs cephHostPVs) {
				f.files[billetDevicesFile] = []string{pvs.osd0.uuid, pvs.rbd.uuid}
			},
			want:     "rbd0 (guest-rbd-uuid), on guests' disks",
			status:   1,
			addsOSD1: true,
		},
		"the file retired": {
			plant: func(f *fakeLVM, _ cephHostPVs) {
				path := filepath.Join(f.dir, "devices", billetDevicesFile)
				if err := os.Rename(path, path+"-unused.20261209.063728"); err != nil {
					f.t.Fatal(err)
				}
			},
			want:   "billet.devices is gone, so LVM reads every device; it was retired as",
			status: exitLVMDevicesUnsafe,
		},
		"LVM reading another file": {
			plant:  func(f *fakeLVM, _ cephHostPVs) { f.name = "" },
			want:   `LVM does not read billet.devices (use_devicesfile=true, devicesfile "")`,
			status: 1,
		},
		"pvs failing": {
			plant: func(f *fakeLVM, pvs cephHostPVs) {
				f.files[billetDevicesFile] = []string{pvs.osd0.uuid}
				f.failPVs = 5
			},
			want:   "could not read this host's PVs",
			status: 1,
		},
		"a listed PV whose device cannot be judged": {
			plant: func(f *fakeLVM, pvs cephHostPVs) {
				gone := lvmPV{name: filepath.Join(f.dir, "no-such-device"), uuid: "gone-uuid"}
				f.filtered = append(f.filtered, gone)
				f.files[billetDevicesFile] = []string{pvs.osd0.uuid, gone.uuid}
			},
			want:   "no-such-device (gone-uuid)",
			status: 1,
		},
		"a listed PV on a device that cannot be judged": {
			plant: func(f *fakeLVM, pvs cephHostPVs) {
				f.files[billetDevicesFile] = []string{pvs.osd0.uuid, "unjudged-uuid"}
			},
			unjudged: true,
			want:     "dm-8 (unjudged-uuid)",
			status:   1,
		},
		"a directory where the file belongs": {
			plant: func(f *fakeLVM, _ cephHostPVs) {
				path := filepath.Join(f.dir, "devices", billetDevicesFile)
				if err := os.Remove(path); err != nil {
					f.t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o755); err != nil {
					f.t.Fatal(err)
				}
			},
			want:   "billet.devices is not a regular file",
			status: 1,
		},
		// AN ADD THAT FAILED is unsafe only because LVM read back the file without its PV.
		"an add that fails": {
			plant: func(f *fakeLVM, pvs cephHostPVs) {
				f.files[billetDevicesFile] = []string{pvs.osd0.uuid}
				f.failAdds = true
			},
			want:   "still does not list /",
			status: exitLVMDevicesUnsafe,
		},
		// A GUEST LISTED BESIDE A HOST PV THAT CANNOT BE ADDED is the unsafe boot first.
		"a guest listed and a host PV that cannot be added": {
			plant: func(f *fakeLVM, pvs cephHostPVs) {
				f.files[billetDevicesFile] = []string{pvs.osd0.uuid, pvs.root.uuid}
				f.failAdds = true
			},
			want:   "Failed to write devices file",
			status: exitLVMDevicesUnsafe,
		},
		"a host PV that cannot be added": {
			plant: func(f *fakeLVM, pvs cephHostPVs) {
				f.files[billetDevicesFile] = []string{pvs.osd0.uuid}
				f.dropAdds = true
			},
			want:   "still does not list /",
			status: exitLVMDevicesUnsafe,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, d := newFakeLVM(t), newLVMDisks(t)
			pvs := plantCephHost(f, d)
			f.use, f.name = true, billetDevicesFile
			f.plantFile(billetDevicesFile, "")
			f.files[billetDevicesFile] = []string{pvs.osd0.uuid, pvs.osd1.uuid}
			if tc.unjudged {
				d.write(filepath.Join(d.dev, "dm-8"), "")
				f.filtered = append(f.filtered, lvmPV{name: filepath.Join(d.dev, "dm-8"), uuid: "unjudged-uuid"})
			}
			tc.plant(f, pvs)
			before := slices.Clone(f.files[billetDevicesFile])

			env, _ := guestDisksEnv()
			err := nodeLVMDevicesReconcile(t.Context(), env, nil, f.host(d))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error saying %q", err, tc.want)
			}
			if got := cli.ExitStatus(err); got != tc.status {
				t.Fatalf("exits %d, want %d: %v", got, tc.status, err)
			}
			want := before
			if tc.addsOSD1 {
				want = append(slices.Clone(before), pvs.osd1.name)
			}
			if !slices.Equal(want, f.files[billetDevicesFile]) {
				t.Fatalf("a refused reconcile left the file %v, want %v", f.files[billetDevicesFile], want)
			}
		})
	}
}

// A GUEST CANNOT STAND IN FOR A HOST PV (#1760 review): a guest that labels its root with an
// OSD's PV UUID is never scanned, so LVM cannot prefer its device, and the OSD is listed by its
// own drive; nor is a guest's disk read at all, whose thin volume would read through to an RBD
// origin whose OSD may be down (#922).
func TestAGuestsDuplicateOfAHostPVIsNeverScanned(t *testing.T) {
	t.Parallel()

	f, d := newFakeLVM(t), newLVMDisks(t)
	pvs := plantCephHost(f, d)
	f.pvs = append(f.pvs, lvmPV{name: d.billetDM("7", "billet-job-dup"), uuid: pvs.osd1.uuid})

	env, _ := guestDisksEnv()
	if err := nodeLVMDevicesBuild(t.Context(), env, nil, f.host(d)); err != nil {
		t.Fatal(err)
	}

	listed, _ := f.listing(billetDevicesFile)
	if len(listed) != 2 || !slices.ContainsFunc(listed, func(pv lvmPV) bool { return pv.name == pvs.osd1.name }) {
		t.Fatalf("%s lists %s, want both OSDs by their own drives", billetDevicesFile, pvNames(listed))
	}
	if misread := f.misread(); len(misread) > 0 {
		t.Fatalf("scanned a guest's disk: %v", misread)
	}
}

// A DEVICE BILLET'S DEVICE-MAPPER HOLDS CARRIES WHAT THE GUEST WROTE THROUGH IT: a loop a
// billet-* linear device is made over is never scanned, so the guest's PV that LVM would find
// on it is not taken for the host's (measured on real LVM, 2026-12-09).
func TestADeviceBilletsDMHoldsIsAGuestsDisk(t *testing.T) {
	t.Parallel()

	f, d := newFakeLVM(t), newLVMDisks(t)
	pvs := plantCephHost(f, d)

	under := lvmPV{name: d.disk("loop9"), uuid: "guest-under-uuid"}
	d.write(filepath.Join(d.sys, "loop9", "holders", "dm-4"), "")
	f.pvs = append(f.pvs, under)

	env, _ := guestDisksEnv()
	if err := nodeLVMDevicesBuild(t.Context(), env, nil, f.host(d)); err != nil {
		t.Fatal(err)
	}

	listed, _ := f.listing(billetDevicesFile)
	if got := pvNames(listed); got != pvNames([]lvmPV{pvs.osd0, pvs.osd1}) {
		t.Fatalf("%s lists %s, want the two OSDs alone", billetDevicesFile, got)
	}
	if misread := f.misread(); len(misread) > 0 {
		t.Fatalf("scanned a guest's disk: %v", misread)
	}
}

// A HOST VOLUME GROUP NAMED billet IS THE HOST'S (#1760 review): its LVs are dm devices named
// billet-<lv>, with LVM's uuid, and the PV beneath them is listed.
func TestAHostVolumeGroupNamedBilletKeepsItsPVs(t *testing.T) {
	t.Parallel()

	f, d := newFakeLVM(t), newLVMDisks(t)
	pvs := plantCephHost(f, d)

	data := lvmPV{name: d.disk("sda"), uuid: "host-billet-vg-uuid"}
	d.write(filepath.Join(d.sys, "dm-30", "dm", "name"), "billet-data\n")
	d.write(filepath.Join(d.sys, "dm-30", "dm", "uuid"), "LVM-Hq0ZrW\n")
	d.write(filepath.Join(d.sys, "sda", "holders", "dm-30"), "")
	f.pvs = append(f.pvs, data)

	env, _ := guestDisksEnv()
	if err := nodeLVMDevicesBuild(t.Context(), env, nil, f.host(d)); err != nil {
		t.Fatal(err)
	}

	listed, _ := f.listing(billetDevicesFile)
	if got := pvNames(listed); got != pvNames([]lvmPV{pvs.osd0, pvs.osd1, data}) {
		t.Fatalf("%s lists %s, want both OSDs and the billet volume group's PV", billetDevicesFile, got)
	}
}

// A DEVICE A GUEST TAKES BETWEEN ITS JUDGEMENT AND THE SCAN (a loop's number reused by a job
// starting) is judged again after it, and the build refuses rather than list what it found.
func TestADeviceAGuestTookDuringTheScanRefusesTheBuild(t *testing.T) {
	t.Parallel()

	f, d := newFakeLVM(t), newLVMDisks(t)
	plantCephHost(f, d)

	loop := lvmPV{name: d.disk("loop3"), uuid: "taken-uuid"}
	f.pvs = append(f.pvs, loop)
	f.afterScan = func() { d.write(filepath.Join(d.sys, "loop3", "holders", "dm-4"), "") }

	env, _ := guestDisksEnv()
	err := nodeLVMDevicesBuild(t.Context(), env, nil, f.host(d))
	if err == nil || !strings.Contains(err.Error(), "loop3 (taken-uuid) was found on a device a guest's disk took meanwhile") {
		t.Fatalf("got %v, want the build refused for the device a guest took", err)
	}
	if listed, _ := f.listing(billetDevicesFile); len(listed) > 0 {
		t.Fatalf("a refused build wrote %s", pvNames(listed))
	}
}

// BILLET CHECK JUDGES THE DEVICES FILE LVM USES (#1760): none is the note it always was; one
// gone, one listing a guest's PV and one missing a host PV each fail, naming it; one it cannot
// read is could-not-tell, and fails nothing.
func TestBilletCheckJudgesLVMsDevicesFile(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		use       bool
		listed    func(pvs cephHostPVs) []string
		remove    bool
		failPVs   int
		failList  bool
		config    *[3]string
		operators bool
		say       string
		// unsaid is what the check must not say.
		unsaid string
		fail   string
	}{
		"no devices file": {say: "note: LVM uses no devices file, so this host's LVM, asked directly, still reads"},
		"the host's PVs alone": {use: true, listed: func(p cephHostPVs) []string { return []string{p.osd0.uuid, p.osd1.uuid} },
			say: "lists this host's 2 PVs and none on guests' disks", unsaid: "whose device is not here"},
		// A DRIVE THAT LEFT (one cephadm replaced keeps its entry) is said, and fails nothing,
		// beside the host's PVs or beside an OSD missing, which still fails.
		"a drive gone": {use: true,
			listed: func(p cephHostPVs) []string { return []string{p.osd0.uuid, p.osd1.uuid, "old-drive-pvid"} },
			say: "lists 1 entries whose device is not here (IDTYPE=sys_wwid IDNAME=old-drive-pvid DEVNAME=/dev/gone " +
				"PVID=old-drive-pvid): a drive replaced or taken out; if it is not coming back, remove each with " +
				"`lvm lvmdevices --devicesfile billet.devices --delpvid <PVID>` (old-drive-pvid)"},
		"a drive gone beside an OSD missing": {use: true,
			listed: func(p cephHostPVs) []string { return []string{p.osd0.uuid, "old-drive-pvid"} },
			say:    "lists 1 entries whose device is not here", fail: "/dev/nvme3n1 (osd1-uuid), on this host's own devices"},
		"the listing failing": {use: true, listed: func(p cephHostPVs) []string { return []string{p.osd0.uuid, p.osd1.uuid} },
			failList: true, say: "could not tell whether every entry of LVM's devices file billet.devices has a device"},
		"an OSD missing": {use: true, listed: func(p cephHostPVs) []string { return []string{p.osd0.uuid} },
			fail: "/dev/nvme3n1 (osd1-uuid), on this host's own devices, so LVM will not activate it"},
		"a guest's PV listed": {use: true,
			listed: func(p cephHostPVs) []string { return []string{p.osd0.uuid, p.osd1.uuid, p.data.uuid} },
			fail:   "guest-data-uuid), on guests' disks"},
		"the file gone": {use: true, remove: true, fail: "billet.devices is gone, so LVM reads every device"},
		"pvs failing": {use: true, listed: func(p cephHostPVs) []string { return []string{p.osd0.uuid, p.osd1.uuid} },
			failPVs: 5, say: "could not tell which PVs LVM's devices file"},
		// COULD-NOT-TELL IS NEVER "NO DEVICES FILE": an lvmconfig that could not read the
		// configuration, or answered one setting alone, says so and fails nothing.
		"lvmconfig failing": {config: &[3]string{"", "  Failed to load config file /etc/lvm/lvmlocal.conf\n", "x"},
			say: "could not tell whether LVM uses a devices file: lvmconfig exited 4"},
		"lvmconfig answering one setting": {config: &[3]string{"use_devicesfile=0\n", "", ""},
			say: "could not tell whether LVM uses a devices file: lvmconfig did not answer both settings"},
		"lvmconfig answering neither 0 nor 1": {config: &[3]string{"use_devicesfile=2\ndevicesfile=\"\"\n", "", ""},
			say: "lvmconfig answered use_devicesfile=2"},
		"a devicesfile naming a path": {config: &[3]string{"use_devicesfile=1\ndevicesfile=\"../x\"\n", "", ""},
			say: "a path rather than a name in its devices directory"},
		// THE OPERATOR'S FILE BY ITS OWN NAME: LVM's default, gone.
		"system.devices gone": {use: true, operators: true, remove: true,
			fail: "/devices/system.devices is gone, so LVM reads every device"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, d := newFakeLVM(t), newLVMDisks(t)
			pvs := plantCephHost(f, d)
			f.use, f.failPVs, f.failList, f.configAnswer = tc.use, tc.failPVs, tc.failList, tc.config
			if tc.use {
				f.name = billetDevicesFile
				if tc.operators {
					f.name = ""
				}
				if !tc.remove {
					f.plantFile(billetDevicesFile, "")
				}
				if tc.listed != nil {
					f.files[billetDevicesFile] = tc.listed(pvs)
				}
			}

			env, out := guestDisksEnv()
			err := checkLVMDevices(t.Context(), env, f.host(d))

			switch {
			case tc.fail != "" && (err == nil || !strings.Contains(err.Error(), tc.fail)):
				t.Fatalf("got %v, want a failure saying %q", err, tc.fail)
			case tc.fail == "" && err != nil:
				t.Fatalf("failed: %v", err)
			case tc.say != "" && !strings.Contains(out.String(), tc.say):
				t.Fatalf("said %q, want %q", out.String(), tc.say)
			case tc.unsaid != "" && strings.Contains(out.String(), tc.unsaid):
				t.Fatalf("said %q, which must not say %q", out.String(), tc.unsaid)
			case tc.config != nil && strings.Contains(out.String(), "LVM uses no devices file"):
				t.Fatalf("read an answer it could not read as no devices file: %q", out.String())
			}
			if misread := f.misread(); len(misread) > 0 {
				t.Fatalf("retired a devices file or scanned a guest's disk: %v", misread)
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
		f.plantFile(billetDevicesFile, "")
		f.files[billetDevicesFile] = []string{pvs.osd0.uuid}

		lvm := f.host(d)
		g.h.lvm = &lvm

		out, err := g.check(maintenance)

		switch {
		case !maintenance && (err == nil || !strings.Contains(err.Error(), "does not list")):
			t.Fatalf("got %v, want the check to fail on the OSD the file does not list", err)
		case maintenance && err != nil:
			t.Fatalf("the upgrade's probe failed: %v", err)
		case maintenance && (!strings.Contains(out, "NOT KEPT") || !strings.Contains(out, "does not list")):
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

// BILLET CHECK ASKS THIS HOST'S LVM (#1760): the guest-disks check is handed the real LVM, its
// configuration where LVM_SYSTEM_DIR puts it, the kernel's block devices and the EBS marks, so
// a check, a build and a reconcile read what LVM itself reads.
func TestTheChecksLVMIsThisHosts(t *testing.T) {
	t.Parallel()

	env, _ := guestDisksEnv()
	env.Getenv = func(key string) string {
		if key == "LVM_SYSTEM_DIR" {
			return "/srv/lvm-elsewhere"
		}

		return ""
	}

	h := thisGuestDisksHost(env)
	if h.lvm == nil {
		t.Fatal("billet check's guest-disks host judges no devices file")
	}

	lvm := *h.lvm
	if lvm.systemDir != "/srv/lvm-elsewhere" || lvm.devDir != "/dev" || lvm.sysBlock != "/sys/class/block" ||
		lvm.marks != ebss3.GuestVolumesDir || lvm.config == nil || lvm.lvm == nil {
		t.Fatalf("the check's LVM is %+v", lvm)
	}

	env.Getenv = func(string) string { return "" }
	if dir := thisLVMHost(env).systemDir; dir != "/etc/lvm" {
		t.Fatalf("with no LVM_SYSTEM_DIR the system directory is %q", dir)
	}
}

// THE ROLE READS WHETHER A RECONCILE CHANGED ANYTHING FROM ITS WORDS: the pattern its
// changed_when matches, read from the role, must match the reconcile's answer when it added
// nothing and only then, or every converge would report a change, which fails a fleet's second
// pass, or none, hiding one.
func TestTheRoleReadsAReconcilesChangeFromItsWords(t *testing.T) {
	t.Parallel()

	role, err := os.ReadFile(filepath.Join("..", "..", "..", "ansible_collections", "junioryono", "billet", "roles",
		"host", "tasks", "lvm-rbd-filter.yml"))
	if err != nil {
		t.Fatal(err)
	}

	found := regexp.MustCompile(`changed_when: billet_lvm_devices_reconcile\.stdout is not search\('([^']*)'\)`).
		FindSubmatch(role)
	if found == nil {
		t.Fatal("lvm-rbd-filter.yml reads no reconcile's change from its words")
	}

	unchanged := regexp.MustCompile(string(found[1]))

	for added, wantUnchanged := range map[int]bool{0: true, 1: false} {
		f, d := newFakeLVM(t), newLVMDisks(t)
		pvs := plantCephHost(f, d)
		f.use, f.name = true, billetDevicesFile
		f.plantFile(billetDevicesFile, "")
		f.files[billetDevicesFile] = []string{pvs.osd0.uuid, pvs.osd1.uuid}
		if added == 1 {
			f.files[billetDevicesFile] = []string{pvs.osd0.uuid}
		}

		env, out := guestDisksEnv()
		if err := nodeLVMDevicesReconcile(t.Context(), env, nil, f.host(d)); err != nil {
			t.Fatal(err)
		}

		if got := unchanged.MatchString(out.String()); got != wantUnchanged {
			t.Fatalf("with %d added the role's pattern %q matched %t on %q", added, unchanged, got, out.String())
		}
	}
}
