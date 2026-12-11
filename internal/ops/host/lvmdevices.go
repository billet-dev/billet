package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/store/ebss3"
)

// billetDevicesFile is the LVM devices file billet keeps (#1760), in the devices directory
// under LVM's system directory. NOT system.devices: while use_devicesfile is 0, Ubuntu's
// default, lvm2 2.03.31 renames the file its configuration names (system.devices unless set)
// to <name>-unused.<date> at any command, a plain pvs or a listing lvmdevices included, and
// leaves a file of another name alone (measured 2026-12-09; 2.03.16 renamed neither). So
// billet's file is built under a name nothing names, and named, with use_devicesfile = 1,
// in one write of lvmlocal.conf: no moment has the setting on and the file missing, where
// cephadm's next pvcreate would make one listing its own PV alone.
const billetDevicesFile = "billet.devices"

// lvmDefaultSystemDir is where LVM reads its configuration unless LVM_SYSTEM_DIR says.
const lvmDefaultSystemDir = "/etc/lvm"

// lvmSystemDir is the directory LVM reads its configuration from, as every lvm command this
// process starts inherits it.
func lvmSystemDir(env cli.Env) string {
	if env.Getenv != nil {
		if dir := env.Getenv("LVM_SYSTEM_DIR"); dir != "" {
			return dir
		}
	}

	return lvmDefaultSystemDir
}

// lvmTool finds one of LVM's binaries on PATH or where Debian and Ubuntu install them, since a
// user whose PATH omits /usr/sbin finds none there.
func lvmTool(name string) (string, error) {
	if path, err := exec.LookPath(name); err == nil {
		return path, nil
	}

	for _, dir := range []string{"/usr/sbin", "/sbin"} {
		if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return path, nil
		}
	}

	return "", fmt.Errorf("no %s on PATH or in /usr/sbin or /sbin", name)
}

// lvmCommand runs `lvm` with args and answers its standard output, its standard error and its
// exit status, as lvmConfig does lvmconfig's. A test replaces it.
var lvmCommand = func(ctx context.Context, args ...string) (string, string, int, error) {
	path, err := lvmTool("lvm")
	if err != nil {
		return "", "", 0, err
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	var stdout, stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	err = cmd.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && ctx.Err() == nil {
		return stdout.String(), stderr.String(), exit.ExitCode(), nil
	}
	if err != nil {
		return "", "", 0, err
	}

	return stdout.String(), stderr.String(), 0, nil
}

// lvmTools runs LVM's two binaries, each answering its standard output, its standard error and
// its exit status, an lvm that ran and exited non-zero not being an error.
type lvmTools func(ctx context.Context, args ...string) (string, string, int, error)

// lvmHost is where the devices file's readers look: LVM's system directory, the kernel's block
// devices, an EBS-attaching node's marks, and the lvmconfig and lvm they run. A test names
// others.
type lvmHost struct {
	systemDir string
	devDir    string
	sysBlock  string
	marks     string
	config    lvmTools
	lvm       lvmTools
}

func thisLVMHost(env cli.Env) lvmHost {
	return lvmHost{systemDir: lvmSystemDir(env), devDir: "/dev", sysBlock: "/sys/class/block",
		marks: ebss3.GuestVolumesDir, config: lvmConfig, lvm: lvmCommand}
}

// exitLVMDevicesUnsafe is the status `billet node lvm-devices reconcile` exits with when the
// file LVM reads would leave a host PV unactivated at the next boot (the file gone, or a host
// PV it does not list and could not be made to): the one answer on which the host role takes
// the setting back out. Any other refusal, a guest's PV listed or a reading it could not make,
// exits 1 and leaves the setting as it was, since taking it out hands LVM every guest's disk.
const exitLVMDevicesUnsafe = 3

// unsafeForBoot is err answered with exitLVMDevicesUnsafe.
func unsafeForBoot(err error) error {
	return &cli.ExitError{Code: exitLVMDevicesUnsafe, Msg: err.Error(), Err: err}
}

func (h lvmHost) devicesDir() string { return filepath.Join(h.systemDir, "devices") }

// run runs lvm and answers its standard output, an exit other than 0 being an error that names
// the command and the last line it wrote.
func (h lvmHost) run(ctx context.Context, args ...string) (string, error) {
	out, stderr, exit, err := h.lvm(ctx, args...)
	if err != nil {
		return "", fmt.Errorf("lvm %s: %w", strings.Join(args, " "), err)
	}
	if exit != 0 {
		return "", fmt.Errorf("lvm %s exited %d: %s", strings.Join(args, " "), exit, strings.TrimSpace(lastLine(stderr)))
	}

	return out, nil
}

// lvmDevicesSetting is whether LVM uses a devices file, and which, as lvmconfig answers for
// what LVM applies.
type lvmDevicesSetting struct {
	use  bool
	name string
}

// file is the name of the devices file LVM reads: an empty setting is LVM's default.
func (s lvmDevicesSetting) file() string {
	if s.name == "" {
		return "system.devices"
	}

	return s.name
}

// billets is whether LVM applies billet's devices file.
func (s lvmDevicesSetting) billets() bool { return s.use && s.name == billetDevicesFile }

// readSetting reads devices/use_devicesfile and devices/devicesfile as LVM applies
// them, defaults included. ONLY LVMCONFIG: it is the one LVM command that never retires a
// devices file, whatever the setting (2.03.31, 2026-12-09).
func (h lvmHost) readSetting(ctx context.Context) (lvmDevicesSetting, error) {
	out, stderr, exit, err := h.config(ctx, "--typeconfig", "full", "devices/use_devicesfile", "devices/devicesfile")

	switch {
	case err != nil:
		return lvmDevicesSetting{}, err
	case exit != 0:
		return lvmDevicesSetting{}, fmt.Errorf("lvmconfig exited %d: %s", exit, strings.TrimSpace(lastLine(stderr)))
	}

	var (
		setting       lvmDevicesSetting
		sawUse, named bool
	)

	for line := range strings.Lines(out) {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}

		switch key {
		case "use_devicesfile":
			switch value {
			case "0":
			case "1":
				setting.use = true
			default:
				return lvmDevicesSetting{}, fmt.Errorf("lvmconfig answered use_devicesfile=%s", value)
			}

			sawUse = true
		case "devicesfile":
			setting.name = strings.Trim(value, `"`)
			named = true
		}
	}

	if !sawUse || !named {
		return lvmDevicesSetting{}, fmt.Errorf("lvmconfig did not answer both settings: %q", strings.TrimSpace(out))
	}
	if strings.ContainsRune(setting.name, '/') {
		return lvmDevicesSetting{}, fmt.Errorf("LVM names its devices file %q, a path rather than a name in its "+
			"devices directory", setting.name)
	}

	return setting, nil
}

// lvmPV is one physical volume as pvs names it.
type lvmPV struct {
	name string
	uuid string
}

// lvmPVs is the host's physical volumes, read with no devices file from the host's own devices
// alone, and the ones LVM uses.
type lvmPVs struct {
	// host are the PVs on the host's own devices.
	host []lvmPV
	// listed are the PVs LVM uses as it is configured: with a devices file, the ones it lists;
	// billet are those of them on a device a guest writes.
	listed, billet []lvmPV
}

// readPVs lists physical volumes: those a named devices file lists, those on devices alone
// with devicesFile "" (no devices file, as `--devicesfile ""` asks, which leaves an existing
// file in place where use_devicesfile=0 in a --config retires it), or, with neither, as LVM is
// configured.
func (h lvmHost) readPVs(ctx context.Context, devicesFile *string, devices []string) ([]lvmPV, error) {
	args := []string{"pvs", "--readonly", "--foreign", "--noheadings", "--separator", "|",
		"--options", "pv_name,pv_uuid"}
	if devicesFile != nil {
		args = append(args, "--devicesfile", *devicesFile)
	}
	if len(devices) > 0 {
		args = append(args, "--devices", strings.Join(devices, ","))
	}

	out, err := h.run(ctx, args...)
	if err != nil {
		return nil, err
	}

	var pvs []lvmPV

	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		name, uuid, ok := strings.Cut(line, "|")
		if !ok || uuid == "" || strings.Contains(uuid, "|") {
			return nil, fmt.Errorf("pvs answered %q, not a name and a UUID", line)
		}
		// A PV LVM knows only by its metadata, its device missing, has no name to judge or list.
		if strings.HasPrefix(name, "[") {
			continue
		}

		pvs = append(pvs, lvmPV{name: name, uuid: uuid})
	}

	return pvs, nil
}

// readHostPVs reads the PVs on the host's own devices, and, with listed, the ones LVM uses as
// configured, each of those judged by the device it is on.
//
// THE HOST'S DEVICES ALONE ARE SCANNED, named to pvs by --devices from the kernel's list, each
// judged first by the rule the guest-disks check judges a /dev/disk link by (guestDisk), a PV's
// label being bytes a guest could have written, as a filesystem's UUID is: a scan of a guest's
// disk would hand LVM's parser what a guest wrote, would read through a job's thin volume into
// its RBD origin, which waits for as long as the OSD holding it is down (#922), and would let a
// PV a guest labelled with a host PV's UUID stand in for it. The listed PVs are read only where
// LVM uses a devices file, since a plain pvs under use_devicesfile=0 retires the file the
// configuration names; a devices file's entries bypass the global filter, so an RBD device it
// lists is seen there. A device that cannot be judged is an error, never the host's.
func (h lvmHost) readHostPVs(ctx context.Context, listed bool) (lvmPVs, error) {
	devices, err := h.hostDevices()
	if err != nil {
		return lvmPVs{}, err
	}

	var out lvmPVs

	if len(devices) > 0 {
		none := ""
		if out.host, err = h.readPVs(ctx, &none, devices); err != nil {
			return lvmPVs{}, err
		}
	}

	// JUDGED AGAIN AFTER THE SCAN: a loop's number is reused at every job, so a device judged
	// the host's may have been given a guest's volume by the time pvs read it.
	for _, pv := range out.host {
		guest, err := h.onGuestDisk(pv)
		if err != nil {
			return lvmPVs{}, err
		}
		if guest {
			return lvmPVs{}, fmt.Errorf("PV %s (%s) was found on a device a guest's disk took meanwhile",
				pv.name, pv.uuid)
		}
	}

	if !listed {
		return out, nil
	}

	if out.listed, err = h.readPVs(ctx, nil, nil); err != nil {
		return lvmPVs{}, err
	}

	for _, pv := range out.listed {
		guest, err := h.onGuestDisk(pv)
		if err != nil {
			return lvmPVs{}, err
		}

		if guest {
			out.billet = append(out.billet, pv)
		}
	}

	return out, nil
}

// hostDevices is every block device the kernel lists that is not a guest's, by its /dev path:
// a device of no size (a loop with nothing behind it, an empty drive) is passed over, and RBD
// and NBD devices, which the global filter rejects in any case, are never named.
func (h lvmHost) hostDevices() ([]string, error) {
	entries, err := os.ReadDir(h.sysBlock)
	if err != nil {
		return nil, err
	}

	var out []string

	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "rbd") || strings.HasPrefix(name, "nbd") {
			continue
		}

		size, err := os.ReadFile(filepath.Join(h.sysBlock, name, "size"))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return nil, fmt.Errorf("%s: %w", name, err)
		case strings.TrimSpace(string(size)) == "0":
			continue
		}

		guest, err := guestDisk(h.sysBlock, h.marks, name, true)
		if err != nil {
			// A DEVICE GONE SINCE IT WAS LISTED (a job's, torn down meanwhile) is passed over;
			// one still there that could not be judged is could-not-tell.
			if _, gone := os.Lstat(filepath.Join(h.sysBlock, name)); errors.Is(gone, fs.ErrNotExist) {
				continue
			}

			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if !guest {
			// The kernel writes a / in a device's name as ! in sysfs (cciss!c0d0).
			out = append(out, filepath.Join(h.devDir, strings.ReplaceAll(name, "!", "/")))
		}
	}

	return out, nil
}

// onGuestDisk judges the device a PV is on.
func (h lvmHost) onGuestDisk(pv lvmPV) (bool, error) {
	resolved, err := filepath.EvalSymlinks(pv.name)
	if err != nil {
		return false, fmt.Errorf("PV %s (%s): %w", pv.name, pv.uuid, err)
	}

	guest, err := guestDisk(h.sysBlock, h.marks, filepath.Base(resolved), true)
	if err != nil {
		return false, fmt.Errorf("PV %s (%s): %w", pv.name, pv.uuid, err)
	}

	return guest, nil
}

// pvsNotIn is each PV of pvs whose UUID is not among in's.
func pvsNotIn(pvs, in []lvmPV) []lvmPV {
	var out []lvmPV

	for _, pv := range pvs {
		if !slices.ContainsFunc(in, func(other lvmPV) bool { return other.uuid == pv.uuid }) {
			out = append(out, pv)
		}
	}

	return out
}

// pvsIn is each PV of pvs whose UUID is among in's.
func pvsIn(pvs, in []lvmPV) []lvmPV {
	var out []lvmPV

	for _, pv := range pvs {
		if slices.ContainsFunc(in, func(other lvmPV) bool { return other.uuid == pv.uuid }) {
			out = append(out, pv)
		}
	}

	return out
}

func pvNames(pvs []lvmPV) string {
	names := make([]string, 0, len(pvs))
	for _, pv := range pvs {
		names = append(names, pv.name+" ("+pv.uuid+")")
	}

	sort.Strings(names)

	return strings.Join(names, ", ")
}

// NodeLVMDevices is `billet node lvm-devices`: the LVM devices file the host role keeps
// (#1760), so LVM's own scans read this host's PVs and never a guest's. Its exit status is its
// verdict, which the role reads.
func NodeLVMDevices(ctx context.Context, env cli.Env, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "build":
			return nodeLVMDevicesBuild(ctx, env, args[1:], thisLVMHost(env))
		case "reconcile":
			return nodeLVMDevicesReconcile(ctx, env, args[1:], thisLVMHost(env))
		}
	}

	return errors.New("billet node lvm-devices: the subcommand is build or reconcile")
}

// nodeLVMDevicesBuild writes billet.devices listing every PV on this host's own devices and
// none on a guest's, while LVM does not yet read it: the host role then names it in
// lvmlocal.conf, with use_devicesfile = 1, in one write. A file of that name already there is
// one LVM does not read, so it is replaced. It is proved by LVM reading it back.
func nodeLVMDevicesBuild(ctx context.Context, env cli.Env, args []string, h lvmHost) error {
	flags := cli.NewFlagSet("billet node lvm-devices build", env.Stdout)
	if err := cli.Parse(flags, args); err != nil {
		return err
	}

	setting, err := h.readSetting(ctx)
	if err != nil {
		return fmt.Errorf("billet node lvm-devices build: could not tell whether LVM uses a devices file: %w", err)
	}

	switch {
	case setting.billets():
		return fmt.Errorf("billet node lvm-devices build: LVM already reads %s, which a build would replace "+
			"under it; `billet node lvm-devices reconcile` adds what it lacks", billetDevicesFile)
	case setting.use:
		return fmt.Errorf("billet node lvm-devices build: LVM uses the devices file %s, which is not billet's; "+
			"billet keeps its own only where LVM uses none", setting.file())
	}

	pvs, err := h.readHostPVs(ctx, false)
	if err != nil {
		return fmt.Errorf("billet node lvm-devices build: could not read this host's PVs: %w", err)
	}

	dir := h.devicesDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("billet node lvm-devices build: %w", err)
	}

	// REPLACED, NEVER ADDED TO: what a file LVM does not read lists was never proved.
	if err := os.Remove(filepath.Join(dir, billetDevicesFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("billet node lvm-devices build: %w", err)
	}

	// A HOST WITH NO PV GETS AN EMPTY FILE, which LVM reads as listing nothing (2.03.31): without
	// one, use_devicesfile = 1 reads every device, and cephadm's next pvcreate would make one.
	if len(pvs.host) == 0 {
		if _, err := (durablefile.Installer{}).Install(dir, billetDevicesFile, 0o600,
			func(io.Writer) error { return nil }); err != nil {
			return fmt.Errorf("billet node lvm-devices build: %w", err)
		}
	}

	for _, pv := range pvs.host {
		if _, err := h.run(ctx, "lvmdevices", "--devicesfile", billetDevicesFile, "--adddev", pv.name); err != nil {
			return fmt.Errorf("billet node lvm-devices build: %w", err)
		}
	}

	name := billetDevicesFile

	listed, err := h.readPVs(ctx, &name, nil)
	if err != nil {
		return fmt.Errorf("billet node lvm-devices build: could not read back %s: %w", billetDevicesFile, err)
	}

	if missing, extra := pvsNotIn(pvs.host, listed), pvsNotIn(listed, pvs.host); len(missing) > 0 || len(extra) > 0 {
		return fmt.Errorf("billet node lvm-devices build: %s read back lists %d PVs where this host has %d "+
			"(missing: %s; not the host's: %s)", billetDevicesFile, len(listed), len(pvs.host), pvNames(missing),
			pvNames(extra))
	}

	fmt.Fprintf(env.Stdout, "lvm      %s lists this host's %d PVs (%s), and none on guests' disks\n",
		filepath.Join(dir, billetDevicesFile), len(pvs.host), pvNames(pvs.host))

	return nil
}

// nodeLVMDevicesReconcile holds billet.devices, which LVM reads, to this host's PVs: it adds
// each PV on the host's own devices the file does not list (one made between the build and
// the switch, or one an operator made under another setting), and refuses, changing nothing,
// when the file is gone or lists a PV on a guest's disk. A PV cephadm makes while LVM reads
// the file is added by its own pvcreate (2.03.31, 2026-12-09). It exits exitLVMDevicesUnsafe
// only where the next boot would leave a host PV unactivated.
func nodeLVMDevicesReconcile(ctx context.Context, env cli.Env, args []string, h lvmHost) error {
	flags := cli.NewFlagSet("billet node lvm-devices reconcile", env.Stdout)
	if err := cli.Parse(flags, args); err != nil {
		return err
	}

	setting, err := h.readSetting(ctx)
	if err != nil {
		return fmt.Errorf("billet node lvm-devices reconcile: could not tell whether LVM uses a devices file: %w", err)
	}
	if !setting.billets() {
		return fmt.Errorf("billet node lvm-devices reconcile: LVM does not read %s (use_devicesfile=%t, "+
			"devicesfile %q)", billetDevicesFile, setting.use, setting.name)
	}

	path := filepath.Join(h.devicesDir(), billetDevicesFile)
	if err := requireDevicesFile(path); err != nil {
		err = fmt.Errorf("billet node lvm-devices reconcile: %w", err)
		if errors.Is(err, errDevicesFileGone) {
			return unsafeForBoot(err)
		}

		return err
	}

	pvs, err := h.readHostPVs(ctx, true)
	if err != nil {
		return fmt.Errorf("billet node lvm-devices reconcile: could not read this host's PVs: %w", err)
	}

	// THE HOST'S PVs ARE ADDED FIRST, even beside a guest's listed: adding one is safe, and a
	// refusal of the guest's alone would keep a file that leaves a host PV unactivated.
	var addErrs []error

	missing := pvsNotIn(pvs.host, pvs.listed)
	for _, pv := range missing {
		if _, err := h.run(ctx, "lvmdevices", "--devicesfile", billetDevicesFile, "--adddev", pv.name); err != nil {
			addErrs = append(addErrs, err)
		}
	}

	listed, err := h.readPVs(ctx, nil, nil)
	if err != nil {
		return fmt.Errorf("billet node lvm-devices reconcile: could not read back %s: %w", path,
			errors.Join(append(addErrs, err)...))
	}

	// ONLY WHAT LVM READ BACK says the next boot is unsafe: an add that failed is that only if
	// the file then does not list its PV.
	if still := pvsNotIn(pvs.host, listed); len(still) > 0 {
		return unsafeForBoot(fmt.Errorf("billet node lvm-devices reconcile: %s still does not list %s: %w", path,
			pvNames(still), errors.Join(addErrs...)))
	}

	if guests := pvsIn(pvs.listed, pvs.billet); len(guests) > 0 {
		return fmt.Errorf("billet node lvm-devices reconcile: %s lists %s, on guests' disks, so LVM reads what "+
			"a guest wrote there; remove each with `lvm lvmdevices --devicesfile %s --deldev`", path, pvNames(guests),
			billetDevicesFile)
	}

	fmt.Fprintf(env.Stdout, "lvm      %s lists this host's %d PVs (%s; %d added), and none on guests' disks\n",
		path, len(pvs.host), pvNames(pvs.host), len(missing))

	return nil
}

// retiredDevicesFiles is each file LVM renamed path to when it retired it (path-unused.<date>),
// read from path's directory by name, never as a pattern: a directory that cannot be read
// names none, since what is said of it is a hint beside the refusal.
func retiredDevicesFiles(path string) []string {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil
	}

	var out []string

	prefix := filepath.Base(path) + "-unused."
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			out = append(out, filepath.Join(filepath.Dir(path), entry.Name()))
		}
	}

	return out
}

// errDevicesFileGone is a devices file LVM is configured to read that is not there.
var errDevicesFileGone = errors.New("gone, so LVM reads every device")

// requireDevicesFile proves path is a regular file: with use_devicesfile = 1 and no file there,
// LVM reads every device, and a pvcreate would make one listing its own PV alone. Only that is
// errDevicesFileGone; a file that cannot be read, or is not a regular file, is could-not-tell.
func requireDevicesFile(path string) error {
	info, err := os.Lstat(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		retired := retiredDevicesFiles(path)
		if len(retired) > 0 {
			return fmt.Errorf("%s is %w; it was retired as %s, which any LVM command run with its devices file "+
				"turned off does", path, errDevicesFileGone, strings.Join(retired, ", "))
		}

		return fmt.Errorf("%s is %w", path, errDevicesFileGone)
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		return fmt.Errorf("%s is not a regular file", path)
	}

	return nil
}

// checkLVMDevices judges what LVM's own scans read on a host whose guests write to billet's
// disks (#1760). Where LVM uses no devices file it says, as before, that LVM asked directly
// still reads guests' disks. Where it uses one, it fails when the file is gone, lists a PV on
// a guest's disk, or does not list one on the host's own devices, which LVM would not
// activate at the next boot; and says could-not-tell when it cannot read them.
func checkLVMDevices(ctx context.Context, env cli.Env, h lvmHost) error {
	setting, err := h.readSetting(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "disks    could not tell whether LVM uses a devices file: %v\n", err)

		return nil
	}

	if !setting.use {
		fmt.Fprintf(env.Stdout, "disks    note: LVM uses no devices file, so this host's LVM, asked directly, "+
			"still reads guests' disks; name the volume group in every vgchange -ay here, never an unscoped "+
			"one, or let the host role keep one (billet_lvm_devices_file, #1760)\n")

		return nil
	}

	path := filepath.Join(h.devicesDir(), setting.file())
	if err := requireDevicesFile(path); err != nil {
		return fmt.Errorf("guest disks: LVM's devices file %w; the host role builds billet's again on its "+
			"next converge (#1760)", err)
	}

	pvs, err := h.readHostPVs(ctx, true)
	if err != nil {
		fmt.Fprintf(env.Stdout, "disks    could not tell which PVs LVM's devices file %s lists: %v\n", path, err)

		return nil
	}

	var errs []error

	if guests := pvsIn(pvs.listed, pvs.billet); len(guests) > 0 {
		errs = append(errs, fmt.Errorf("guest disks: LVM's devices file %s lists %s, on guests' disks, so LVM "+
			"reads what a guest wrote there; remove each with `lvm lvmdevices --devicesfile %s --deldev`", path,
			pvNames(guests), setting.file()))
	}

	if missing := pvsNotIn(pvs.host, pvs.listed); len(missing) > 0 {
		errs = append(errs, fmt.Errorf("guest disks: LVM's devices file %s does not list %s, on this host's "+
			"own devices, so LVM will not activate it at the next boot; `billet node lvm-devices reconcile` "+
			"adds it, as the host role's converge does", path, pvNames(missing)))
	}

	// SAID WHATEVER ELSE FAILS, and failing nothing: an entry with no device is a drive that
	// left (one cephadm replaced keeps its old entry), which no boot needs.
	h.noteGoneEntries(ctx, env, setting.file())

	if failure := errors.Join(errs...); failure != nil {
		return failure
	}

	fmt.Fprintf(env.Stdout, "disks    LVM's devices file %s lists this host's %d PVs and none on guests' disks\n",
		path, len(pvs.host))

	return nil
}

// noteGoneEntries says which entries of LVM's devices file name lead to no device. LVM lists
// such an entry as `Device none IDTYPE=… IDNAME=… DEVNAME=… PVID=…` on its standard output and
// exits 0, and its pvs lists nothing of it (lvm2 2.03.16 and 2.03.31, a detached loop device,
// 2026-12-11). It is removed by its PVID, having no device to name.
func (h lvmHost) noteGoneEntries(ctx context.Context, env cli.Env, name string) {
	out, err := h.run(ctx, "lvmdevices", "--devicesfile", name)
	if err != nil {
		fmt.Fprintf(env.Stdout, "disks    could not tell whether every entry of LVM's devices file %s has a "+
			"device: %v\n", name, err)

		return
	}

	var gone, pvids []string

	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != "Device" || fields[1] != "none" {
			continue
		}

		gone = append(gone, strings.Join(fields[2:], " "))

		for _, field := range fields[2:] {
			if pvid, ok := strings.CutPrefix(field, "PVID="); ok {
				pvids = append(pvids, pvid)
			}
		}
	}

	if len(gone) == 0 {
		return
	}

	fmt.Fprintf(env.Stdout, "disks    note: LVM's devices file %s lists %d entries whose device is not here "+
		"(%s): a drive replaced or taken out; if it is not coming back, remove each with `lvm lvmdevices "+
		"--devicesfile %s --delpvid <PVID>` (%s)\n", name, len(gone), strings.Join(gone, "; "), name,
		strings.Join(pvids, ", "))
}
