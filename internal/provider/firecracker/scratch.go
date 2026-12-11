package firecracker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/loopdev"
	"github.com/billet-dev/billet/internal/provider"
)

// A suspension's or a resume's encrypted scratch (#514): the one place a generation's state
// and memory exist unsealed, as a VMM writes them at a capture or reads them at a load. A
// sparse file of its own under the node's scratch directory, given a loop device, mapped by
// dm-crypt (aes-xts-plain64) under a random 512-bit key that only this process's memory
// holds, and an ext4 filesystem made on the mapping, so what the VMM writes reaches the
// host's disk only as ciphertext under a key that dies with the mapping.
//
// EVERY NAME IS THE COMPUTE'S, recorded in its jail before what it names is made, and each is
// removed by that exact name alone: the file by its path, the mapping by its name, and a loop
// device only as one the kernel says backs that file.
//
// THE KEY TRAVELS ONLY IN dmsetup's TABLE, written on its standard input, never in an
// argument, the environment or a file, and is never logged.

// WithScratch makes suspensions' and resumes' scratch files under dir, which the node's state
// directory holds; without it this provider makes none, and so suspends nothing.
func WithScratch(dir string) Option {
	return func(p *Provider) { p.scratchDir = dir }
}

// scratchRecord is a scratch as its jail records it, before any part is made: the file, the
// mapping, and where it is mounted once it is.
type scratchRecord struct {
	File   string `json:"file"`
	Mapper string `json:"mapper"`
	Mount  string `json:"mount,omitempty"`
	// FileDev and FileIno are the file's device and inode, as stat(2) gave them once it was made
	// and before any loop device was attached to it (#1845): a loop over it is let go by them,
	// even once the file is removed under it. Absent from a record an earlier billet wrote, or
	// one written before the file was made, whose file is then read for them.
	FileDev uint64 `json:"file_dev,omitempty"`
	FileIno uint64 `json:"file_ino,omitempty"`
}

// scratchMapperPrefix begins a scratch's dm-crypt mapping's name, which ends in its compute's
// lease id.
const scratchMapperPrefix = "billet-scratch-"

// A resume's scratch is a second one beside a suspension's (#514): a resumed VMM's memory is
// mapped from the file it was loaded from for as long as the VMM runs, so a later suspension of
// it captures onto a scratch of its own. Its file and mapping end in resumeScratchSuffix, and it
// is mounted on the host, before the jailer copies the host's mounts, at resumeMount in the jail.
const (
	resumeScratchSuffix = "-resume"
	resumeMount         = "billet-resume"
)

// scratchFor is the scratch of instance, by the names it is made under.
func (p *Provider) scratchFor(instance string) (scratchRecord, error) {
	if p.scratchDir == "" {
		return scratchRecord{}, fmt.Errorf("firecracker: %w", errNoScratch)
	}

	lease, ours := provider.LeaseOf(instance)
	if !ours || !isWorkspaceID(lease) {
		return scratchRecord{}, fmt.Errorf("firecracker: %s names no compute a scratch is made for", bounded(instance))
	}

	// THE DIRECTORY'S OWN PATH, EVERY LINK IN IT RESOLVED: the kernel names a loop device's backing
	// file by its resolved path, and a scratch's loop device is found again only by that name, so
	// a state directory reached through a link (one on a volume of its own) would leave every one
	// attached to a deleted file.
	if err := os.MkdirAll(p.scratchDir, 0o700); err != nil {
		return scratchRecord{}, fmt.Errorf("firecracker: make the scratch directory: %w", err)
	}

	dir, err := filepath.EvalSymlinks(p.scratchDir)
	if err != nil {
		return scratchRecord{}, fmt.Errorf("firecracker: resolve the scratch directory: %w", err)
	}

	return scratchRecord{
		File:   filepath.Join(dir, lease+".img"),
		Mapper: scratchMapperPrefix + lease,
	}, nil
}

// resumeScratchFor is the scratch a resume of instance into j loads its generation from, by
// the names it is made under and the place in j it is mounted.
func (p *Provider) resumeScratchFor(instance string, j jail) (scratchRecord, error) {
	s, err := p.scratchFor(instance)
	if err != nil {
		return scratchRecord{}, err
	}

	lease := strings.TrimSuffix(filepath.Base(s.File), ".img")

	return scratchRecord{
		File:   filepath.Join(filepath.Dir(s.File), lease+resumeScratchSuffix+".img"),
		Mapper: s.Mapper + resumeScratchSuffix,
		Mount:  filepath.Join(j.root(), resumeMount),
	}, nil
}

// errNoScratch is a node configured to make no scratch.
var errNoScratch = errors.New("this node makes no encrypted scratch")

// ErrScratchMissing is a host without something a scratch is made with, and ErrScratchUntold
// one where whether it has it could not be told; ScratchReady wraps each it found.
var (
	ErrScratchMissing = errors.New("this host cannot make a suspension's encrypted scratch")
	ErrScratchUntold  = errors.New("whether this host can make a suspension's encrypted scratch could not be told")
)

// check refuses a record that is not instance's scratch: a recorded name this provider would
// not make for it is never acted on.
//
// ITS FILE BY ITS OWN NAME, WHEREVER IT WAS MADE: the directory is the one resolved when the
// scratch was made, which a node.state_dir changed since, or a link in it moved, no longer
// gives, and a record judged against today's would keep its jail for ever. The file's name is
// its compute's, and its path is a clean absolute one, so nothing else is ever removed.
func (s scratchRecord) check(instance string) error {
	lease, ours := provider.LeaseOf(instance)
	if !ours || !isWorkspaceID(lease) {
		return fmt.Errorf("firecracker: %s names no compute a scratch is made for", bounded(instance))
	}

	// NO MOUNT RECORDED: a suspension's scratch is mounted only at the one place inside its VMM's
	// chroot (scratchMount), which no record names, so a record naming one is not its own.
	if !filepath.IsAbs(s.File) || filepath.Clean(s.File) != s.File || filepath.Base(s.File) != lease+".img" ||
		s.Mapper != scratchMapperPrefix+lease || s.Mount != "" {
		return fmt.Errorf("firecracker: %s's record names a scratch that is not its own", instance)
	}

	return nil
}

// checkResume refuses a record that is not the scratch a resume of instance into j made, by
// the same rules as check, its mount the one place in j a resume's is.
func (s scratchRecord) checkResume(instance string, j jail) error {
	lease, ours := provider.LeaseOf(instance)
	if !ours || !isWorkspaceID(lease) {
		return fmt.Errorf("firecracker: %s names no compute a scratch is made for", bounded(instance))
	}

	if !filepath.IsAbs(s.File) || filepath.Clean(s.File) != s.File ||
		filepath.Base(s.File) != lease+resumeScratchSuffix+".img" ||
		s.Mapper != scratchMapperPrefix+lease+resumeScratchSuffix || s.Mount != filepath.Join(j.root(), resumeMount) {
		return fmt.Errorf("firecracker: %s's record names a resume's scratch that is not its own", instance)
	}

	return nil
}

// scratchDevice is s's mapped device, under device-mapper's nodes.
func (p *Provider) scratchDevice(s scratchRecord) string { return filepath.Join(p.mapperDir, s.Mapper) }

// The commands a scratch is made with, which the host role installs and billet check asks
// for (ScratchReady).
const (
	dmsetupBinary  = "dmsetup"
	losetupBinary  = "losetup"
	mkfsExt4Binary = "mkfs.ext4"
)

// dmCryptModule is the kernel's dm-crypt, as /sys/module names it once it is loaded.
const dmCryptModule = "/sys/module/dm_crypt"

// dmCryptObject is dm-crypt's module as the kernel's module lists name it, built in
// (modules.builtin) or loadable (modules.dep), either of which device-mapper loads on a
// mapping's first use of the crypt target.
const dmCryptObject = "/dm-crypt.ko"

// kernelModules is where each kernel release's modules and their lists are.
const kernelModules = "/lib/modules"

// dmCryptAvailable reports whether this kernel has dm-crypt: loaded, or listed built in or
// loadable for its release. A list that cannot be read, but for one that is not there, is
// could-not-tell, never "not in the kernel".
func (p *Provider) dmCryptAvailable() (bool, error) {
	switch _, err := os.Stat(p.dmCrypt); {
	case err == nil:
		return true, nil
	case !errors.Is(err, fs.ErrNotExist):
		return false, fmt.Errorf("firecracker: whether dm-crypt is loaded could not be told: %w", err)
	}

	dir := p.modulesDir
	if dir == "" {
		var uts unix.Utsname
		if err := unix.Uname(&uts); err != nil {
			return false, fmt.Errorf("firecracker: which kernel this is could not be told: %w", err)
		}

		dir = filepath.Join(kernelModules, unix.ByteSliceToString(uts.Release[:]))
	}

	read := 0

	for _, list := range []string{"modules.builtin", "modules.dep"} {
		raw, err := os.ReadFile(filepath.Join(dir, list))

		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return false, fmt.Errorf("firecracker: the kernel's %s could not be read: %w", list, err)
		}

		read++

		for line := range strings.Lines(string(raw)) {
			object, _, _ := strings.Cut(strings.TrimSpace(line), ":")
			if strings.HasSuffix(object, dmCryptObject) || strings.HasSuffix(object, dmCryptObject+".zst") ||
				strings.HasSuffix(object, dmCryptObject+".xz") || strings.HasSuffix(object, dmCryptObject+".gz") {
				return true, nil
			}
		}
	}

	// NEITHER LIST THERE SAYS NOTHING OF THE KERNEL: a kernel installed without its tree, or a
	// unit that hides it (ProtectKernelModules), and dm-crypt built in has no /sys/module entry.
	if read == 0 {
		return false, fmt.Errorf("firecracker: whether dm-crypt is in the kernel could not be told: neither "+
			"modules.builtin nor modules.dep is under %s", dir)
	}

	return false, nil
}

// ScratchReady is nil when this host can make a suspension's encrypted scratch: a scratch
// directory configured, the commands it is made with on the path, and dm-crypt in the kernel.
// Anything missing names itself, and anything that could not be told says so apart.
func (p *Provider) ScratchReady() error {
	if p.scratchDir == "" {
		return fmt.Errorf("firecracker: %w", errNoScratch)
	}

	var (
		missing []string
		untold  []error
	)

	for _, bin := range []string{dmsetupBinary, losetupBinary, mkfsExt4Binary} {
		switch _, err := p.lookPath(bin); {
		case errors.Is(err, exec.ErrNotFound):
			missing = append(missing, bin)
		case err != nil:
			untold = append(untold, fmt.Errorf("whether %s is on the path: %w", bin, err))
		}
	}

	switch has, err := p.dmCryptAvailable(); {
	case err != nil:
		untold = append(untold, err)
	case !has:
		missing = append(missing, "the dm_crypt kernel module")
	}

	var errs []error

	if len(missing) > 0 {
		errs = append(errs, fmt.Errorf("firecracker: %w without %s", ErrScratchMissing, strings.Join(missing, ", ")))
	}

	if len(untold) > 0 {
		errs = append(errs, fmt.Errorf("firecracker: %w: %w", ErrScratchUntold, errors.Join(untold...)))
	}

	return errors.Join(errs...)
}

// scratchSlack is what a scratch holds beyond the guest's memory: its state file, bounded by
// maxCapturedState, and the filesystem's own metadata, with room to spare.
const scratchSlack = maxCapturedState + 192<<20

// scratchSize is the size of the scratch a guest of memory bytes needs, in whole MiB.
func scratchSize(memory int64) int64 {
	const mib = 1 << 20

	return (memory + scratchSlack + mib - 1) / mib * mib
}

// makeScratch makes s, a scratch of size bytes, afresh: whatever an earlier attempt left under
// its names is removed first (removeScratch), then the sparse file, its loop device, the
// dm-crypt mapping under a key drawn now, and the filesystem. A failure removes what it made,
// and says so if it cannot. The caller records s before asking.
//
// made records s with its file's identity, once the file is made and before any loop device is
// attached to it, so a loop over the file is let go by it whatever becomes of the file.
func (p *Provider) makeScratch(ctx context.Context, s scratchRecord, size int64, made func(scratchRecord) error) error {
	// WHOLE SECTORS, AND SOME: a mapping's table counts 512-byte sectors, and one that rounds a
	// size down maps less than the file holds.
	if size <= 0 || size%512 != 0 {
		return fmt.Errorf("firecracker: a scratch of %d bytes is not one of whole sectors", size)
	}

	if err := p.removeScratch(ctx, s); err != nil {
		return fmt.Errorf("firecracker: remove what an earlier attempt left of the scratch %s: %w", s.File, err)
	}

	// THE CLEANUP OF A FAILED SCRATCH IS BOUNDED, as an unwind's is: it runs under the caller's
	// lease lock, which a hung command would otherwise hold for ever.
	fail := func(err error) error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.bootWait)
		defer cancel()

		if rmErr := p.removeScratch(cleanup, s); rmErr != nil {
			return errors.Join(err, fmt.Errorf("firecracker: and the scratch %s could not be removed: %w", s.File,
				rmErr))
		}

		return err
	}

	// ROOT'S ALONE, an existing directory's mode tightened, as the generations' is.
	if err := os.MkdirAll(filepath.Dir(s.File), 0o700); err != nil {
		return fmt.Errorf("firecracker: make the scratch directory: %w", err)
	}

	if err := os.Chmod(filepath.Dir(s.File), 0o700); err != nil {
		return fmt.Errorf("firecracker: keep the scratch directory root's alone: %w", err)
	}

	f, err := os.OpenFile(s.File, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fail(fmt.Errorf("firecracker: create the scratch %s: %w", s.File, err))
	}

	if err := f.Truncate(size); err != nil {
		_ = f.Close()

		return fail(fmt.Errorf("firecracker: size the scratch %s: %w", s.File, err))
	}

	if err := f.Close(); err != nil {
		return fail(fmt.Errorf("firecracker: close the scratch %s: %w", s.File, err))
	}

	info, err := os.Stat(s.File)
	if err != nil {
		return fail(fmt.Errorf("firecracker: read the scratch %s it made: %w", s.File, err))
	}

	dev, ino, ok := loopdev.FileOf(info)
	if !ok || ino == 0 {
		return fail(fmt.Errorf("firecracker: cannot tell which file the scratch %s is", s.File))
	}

	s.FileDev, s.FileIno = dev, ino

	if err := made(s); err != nil {
		return fail(fmt.Errorf("firecracker: record the scratch %s's file: %w", s.File, err))
	}

	out, err := p.run(ctx, losetupBinary, []string{"--find", "--show", s.File})
	if err != nil {
		return fail(fmt.Errorf("firecracker: give the scratch %s a loop device: %w", s.File, err))
	}

	loop := strings.TrimSpace(string(out))
	if !isLoopDevice(loop) {
		return fail(fmt.Errorf("firecracker: losetup answered %s for the scratch %s, which is not a loop device",
			bounded(loop), s.File))
	}

	if err := p.mapScratch(ctx, s, loop, size); err != nil {
		return fail(err)
	}

	// A FILESYSTEM FOR TWO FILES: mkfs's default inode tables and resize reserve take a sixty-fourth
	// of it, more than its slack from a guest of about 13 GiB up, so it has sixteen inodes and none.
	if _, err := p.run(ctx, mkfsExt4Binary, []string{"-q", "-F", "-m", "0", "-N", "16",
		"-O", "^has_journal,^resize_inode", "-E", "lazy_itable_init=1,nodiscard", p.scratchDevice(s)}); err != nil {
		return fail(fmt.Errorf("firecracker: make the scratch %s's filesystem: %w", s.Mapper, err))
	}

	return nil
}

// mapScratch maps loop through dm-crypt as s's mapping, under a key drawn here and written on
// dmsetup's standard input inside its table, and then forgotten.
func (p *Provider) mapScratch(ctx context.Context, s scratchRecord, loop string, size int64) error {
	key := make([]byte, 64)
	if _, err := rand.Read(key); err != nil {
		return fmt.Errorf("firecracker: draw the scratch %s's key: %w", s.Mapper, err)
	}

	// THE KEY IN NO STRING, AND IN ONE BUFFER: encoded into bytes that are cleared, and the
	// table built in one allocation large enough that no append moves it, so clearing it clears
	// every copy.
	encoded := make([]byte, hex.EncodedLen(len(key)))
	hex.Encode(encoded, key)

	table := make([]byte, 0, 256+len(loop))
	table = fmt.Appendf(table, "0 %d crypt aes-xts-plain64 ", size/512)
	table = append(table, encoded...)
	table = fmt.Appendf(table, " 0 %s 0\n", loop)

	clear(key)
	clear(encoded)

	_, err := p.runInput(ctx, dmsetupBinary, []string{"create", s.Mapper}, table)

	clear(table)

	if err != nil {
		return fmt.Errorf("firecracker: map the scratch %s: %w", s.Mapper, err)
	}

	return nil
}

// removeScratch removes s by its names, each already gone being success: its mount, when
// recorded (unmountScratch), its mapping, every loop device the kernel says backs its file,
// and the file. Never forced: a mapping or a loop device something still holds fails the
// removal, which is asked again.
//
// A LOOP DEVICE IS LET GO ONLY WHILE THE KERNEL SAYS IT IS OVER THE SCRATCH'S FILE, by the file's
// device and inode, on the descriptor that read it (#1845), never `losetup --detach` by the name
// the listing gave: a device torn down after the listing may have its number taken by another
// attach. The identity is the one s recorded when the file was made, so a loop over a file
// removed under it is still let go; a record without one (an earlier billet's) has its file read,
// and a file that cannot be read then is could-not-tell.
func (p *Provider) removeScratch(ctx context.Context, s scratchRecord) error {
	if s.Mount != "" {
		if err := p.unmountHost(s.Mount); err != nil {
			return err
		}
	}

	if err := p.removeScratchMapping(ctx, s); err != nil {
		return err
	}

	loops, err := p.scratchLoops(ctx, s.File)
	if err != nil {
		return err
	}

	if len(loops) > 0 {
		dev, ino, err := s.fileIdentity()
		if err != nil {
			return fmt.Errorf("firecracker: %s are listed over the scratch %s: %w", strings.Join(loops, ", "), s.File,
				err)
		}

		for _, loop := range loops {
			if err := p.detachLoopWithin(ctx, loop, func(st loopdev.Status) bool { return st.IsFile(dev, ino) }); err != nil {
				return fmt.Errorf("firecracker: detach %s from the scratch %s: %w", loop, s.File, err)
			}
		}
	}

	// PROVED DETACHED BY THE KERNEL'S LISTING, never by losetup's answer: a loop device something
	// still holds is only marked to detach when it is let go, and the file stays its backing.
	if len(loops) > 0 {
		left, err := p.scratchLoops(ctx, s.File)
		if err != nil {
			return err
		}

		if len(left) > 0 {
			return fmt.Errorf("firecracker: %s still back the scratch %s after their detach", strings.Join(left, ", "),
				s.File)
		}
	}

	if err := os.Remove(s.File); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("firecracker: remove the scratch %s: %w", s.File, err)
	}

	return nil
}

// detachLoopFn is the provider's detachLoop, the kernel's (loopdev.DetachIf) for a provider built
// without New.
func (p *Provider) detachLoopFn() func(string, func(loopdev.Status) bool) (bool, error) {
	if p.detachLoop == nil {
		return loopdev.DetachIf
	}

	return p.detachLoop
}

// detachLoopWithin is detachLoopFn's detach waited for at most until ctx ends, as a command's
// is (loopdev.DetachIfWithin): the scratch's cleanup runs under its caller's lease lock.
func (p *Provider) detachLoopWithin(ctx context.Context, loop string, match func(loopdev.Status) bool) error {
	done := make(chan error, 1)

	go func() {
		_, err := p.detachLoopFn()(loop, match)
		done <- err
	}()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("detach %s: %w", loop, ctx.Err())
	}
}

// withIdentityOf is s with the file identity prior recorded, when prior names the same file: an
// earlier attempt's record keeps telling its loop by it while this attempt removes what it left.
func (s scratchRecord) withIdentityOf(prior *scratchRecord) scratchRecord {
	if prior != nil && prior.File == s.File && prior.FileIno != 0 {
		s.FileDev, s.FileIno = prior.FileDev, prior.FileIno
	}

	return s
}

// fileIdentity is s's file's device and inode: those s recorded, or, for a record without them,
// its file's as it reads now.
func (s scratchRecord) fileIdentity() (uint64, uint64, error) {
	if s.FileIno != 0 {
		return s.FileDev, s.FileIno, nil
	}

	info, err := os.Stat(s.File)
	if err != nil {
		return 0, 0, fmt.Errorf("its record names no file identity, and its file cannot be read to tell them its "+
			"own: %w", err)
	}

	dev, ino, ok := loopdev.FileOf(info)
	if !ok || ino == 0 {
		return 0, 0, errors.New("its record names no file identity, and its file says none")
	}

	return dev, ino, nil
}

// removeScratchMapping removes s's mapping, one already gone being success: absent by the
// kernel's own table of device-mapper devices (mappingExists), never by a node under /dev or an
// error's words alone, and proved gone after its removal the same way.
func (p *Provider) removeScratchMapping(ctx context.Context, s scratchRecord) error {
	switch exists, err := p.mappingExists(s.Mapper); {
	case err != nil:
		return err
	case !exists:
		return nil
	}

	_, removeErr := p.run(ctx, dmsetupBinary, []string{"remove", "--retry", s.Mapper})

	switch exists, err := p.mappingExists(s.Mapper); {
	case err != nil:
		return errors.Join(removeErr, err)
	case exists:
		return errors.Join(fmt.Errorf("firecracker: the scratch mapping %s is still there after its removal",
			s.Mapper), removeErr)
	}

	return nil
}

// mappingExists reports whether the kernel holds a device-mapper device named name, by its own
// table (/sys/block/dm-*/dm/name). A device whose name cannot be read is could-not-tell, but for
// one that went while it was read.
func (p *Provider) mappingExists(name string) (bool, error) {
	entries, err := os.ReadDir(p.sysBlock)
	if err != nil {
		return false, fmt.Errorf("firecracker: read the kernel's block devices: %w", err)
	}

	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "dm-") {
			continue
		}

		raw, err := os.ReadFile(filepath.Join(p.sysBlock, e.Name(), "dm", "name"))

		switch {
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, unix.ENODEV):
			// GONE WHILE IT WAS READ: sysfs answers either for a device removed meanwhile.
			continue
		case err != nil:
			return false, fmt.Errorf("firecracker: read the name of device-mapper device %s: %w", e.Name(), err)
		case strings.TrimSpace(string(raw)) == name:
			return true, nil
		}
	}

	return false, nil
}

// scratchLoops lists the loop devices the kernel says back file, by losetup's json listing,
// which names each device's backing file. A listing that cannot be read is an error, never
// "none".
func (p *Provider) scratchLoops(ctx context.Context, file string) ([]string, error) {
	out, err := p.run(ctx, losetupBinary, []string{"--list", "--json", "--output", "NAME,BACK-FILE"})
	if err != nil {
		return nil, fmt.Errorf("firecracker: list the host's loop devices: %w", err)
	}

	// NOTHING PRINTED IS NO LOOP DEVICE: losetup prints no document when none is set up.
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, nil
	}

	var listing struct {
		Devices *[]struct {
			Name     string  `json:"name"`
			BackFile *string `json:"back-file"`
		} `json:"loopdevices"`
	}

	if err := json.Unmarshal(out, &listing); err != nil || listing.Devices == nil {
		return nil, errors.New("firecracker: losetup did not list the host's loop devices as json")
	}

	var found []string

	for _, d := range *listing.Devices {
		if !isLoopDevice(d.Name) {
			return nil, fmt.Errorf("firecracker: losetup listed %s, which is not a loop device", bounded(d.Name))
		}

		// A DEVICE WHOSE FILE WAS REMOVED SAYS SO AFTER ITS NAME.
		if d.BackFile != nil && strings.TrimSuffix(*d.BackFile, " (deleted)") == file {
			found = append(found, d.Name)
		}
	}

	return found, nil
}

// isLoopDevice reports whether name is /dev/loop and a number.
func isLoopDevice(name string) bool {
	n, ok := strings.CutPrefix(name, "/dev/loop")
	if !ok || n == "" {
		return false
	}

	_, err := strconv.ParseUint(n, 10, 32)

	return err == nil
}

// execRunnerInput is execRunner with input, a secret, written on the child's standard input.
//
// NOTHING THE CHILD WROTE IS QUOTED, unlike execRunner: a command given a secret may echo what
// it could not parse of it, so its error says only how it exited.
func execRunnerInput(ctx context.Context, bin string, args []string, input []byte) ([]byte, error) {
	// #nosec G204 -- as execRunner's.
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = waitDelay
	cmd.Stdin = bytes.NewReader(input)

	// AN EXIT ERROR SAYS ITS STATUS ALONE, its captured standard error never read nor carried:
	// the error wraps no *exec.ExitError, whose Stderr a caller could take out of it.
	out, err := cmd.Output()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return nil, fmt.Errorf("%s: exit status %d", filepath.Base(bin), exitErr.ExitCode())
	}

	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(bin), err)
	}

	return out, nil
}
