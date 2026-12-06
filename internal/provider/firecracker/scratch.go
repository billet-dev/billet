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

	"github.com/junioryono/billet/internal/provider"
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
}

// scratchMapperPrefix begins a scratch's dm-crypt mapping's name, which ends in its compute's
// lease id.
const scratchMapperPrefix = "billet-scratch-"

// scratchFor is the scratch of instance, by the names it is made under.
func (p *Provider) scratchFor(instance string) (scratchRecord, error) {
	if p.scratchDir == "" {
		return scratchRecord{}, fmt.Errorf("firecracker: %w", errNoScratch)
	}

	lease, ours := provider.LeaseOf(instance)
	if !ours || !isWorkspaceID(lease) {
		return scratchRecord{}, fmt.Errorf("firecracker: %s names no compute a scratch is made for", bounded(instance))
	}

	return scratchRecord{
		File:   filepath.Join(p.scratchDir, lease+".img"),
		Mapper: scratchMapperPrefix + lease,
	}, nil
}

// errNoScratch is a node configured to make no scratch.
var errNoScratch = errors.New("this node makes no encrypted scratch")

// check refuses a record that is not instance's scratch: a recorded name this provider would
// not make for it is never acted on.
func (s scratchRecord) check(p *Provider, instance string) error {
	want, err := p.scratchFor(instance)
	if err != nil {
		return err
	}

	if s.File != want.File || s.Mapper != want.Mapper {
		return fmt.Errorf("firecracker: %s's record names a scratch that is not its own", instance)
	}

	return nil
}

// device is the scratch's mapped device.
func (s scratchRecord) device() string { return "/dev/mapper/" + s.Mapper }

// The commands a scratch is made with, which the host role installs and billet check asks
// for (ScratchReady).
const (
	dmsetupBinary  = "dmsetup"
	losetupBinary  = "losetup"
	mkfsExt4Binary = "mkfs.ext4"
)

// dmCryptModule is the kernel's dm-crypt, as /sys/module names it once it is loaded or built in.
const dmCryptModule = "/sys/module/dm_crypt"

// ScratchReady is nil when this host can make a suspension's encrypted scratch: a scratch
// directory configured, the commands it is made with on the path, and dm-crypt in the kernel.
// Anything missing names itself.
func (p *Provider) ScratchReady() error {
	if p.scratchDir == "" {
		return fmt.Errorf("firecracker: %w", errNoScratch)
	}

	var missing []string

	for _, bin := range []string{dmsetupBinary, losetupBinary, mkfsExt4Binary} {
		if _, err := p.lookPath(bin); err != nil {
			missing = append(missing, bin)
		}
	}

	if _, err := os.Stat(p.dmCrypt); err != nil {
		missing = append(missing, "the dm_crypt kernel module")
	}

	if len(missing) > 0 {
		return fmt.Errorf("firecracker: this host cannot make a suspension's encrypted scratch without %s",
			strings.Join(missing, ", "))
	}

	return nil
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
func (p *Provider) makeScratch(ctx context.Context, s scratchRecord, size int64) error {
	if err := p.removeScratch(ctx, s); err != nil {
		return fmt.Errorf("firecracker: remove what an earlier attempt left of the scratch %s: %w", s.File, err)
	}

	fail := func(err error) error {
		if rmErr := p.removeScratch(context.WithoutCancel(ctx), s); rmErr != nil {
			return errors.Join(err, fmt.Errorf("firecracker: and the scratch %s could not be removed: %w", s.File,
				rmErr))
		}

		return err
	}

	if err := os.MkdirAll(filepath.Dir(s.File), 0o700); err != nil {
		return fmt.Errorf("firecracker: make the scratch directory: %w", err)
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

	if _, err := p.run(ctx, mkfsExt4Binary, []string{"-q", "-F", "-m", "0", "-O", "^has_journal",
		"-E", "lazy_itable_init=1,nodiscard", s.device()}); err != nil {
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

	table := fmt.Appendf(nil, "0 %d crypt aes-xts-plain64 %s 0 %s 0\n", size/512, hex.EncodeToString(key), loop)

	clear(key)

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
func (p *Provider) removeScratch(ctx context.Context, s scratchRecord) error {
	if s.Mount != "" {
		if err := unmountScratch(s.Mount); err != nil {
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

	for _, loop := range loops {
		if _, err := p.run(ctx, losetupBinary, []string{"--detach", loop}); err != nil {
			return fmt.Errorf("firecracker: detach %s from the scratch %s: %w", loop, s.File, err)
		}
	}

	if err := os.Remove(s.File); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("firecracker: remove the scratch %s: %w", s.File, err)
	}

	return nil
}

// removeScratchMapping removes s's mapping, one already gone being success: absent by its
// device node, which the kernel's device-mapper keeps while the mapping exists, never by an
// error's words alone.
func (p *Provider) removeScratchMapping(ctx context.Context, s scratchRecord) error {
	if _, err := os.Lstat(s.device()); errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if _, err := p.run(ctx, dmsetupBinary, []string{"remove", s.Mapper}); err != nil {
		// GONE MEANWHILE, by the node the kernel's devices keep, is gone.
		if _, statErr := os.Lstat(s.device()); errors.Is(statErr, fs.ErrNotExist) {
			return nil
		}

		return fmt.Errorf("firecracker: remove the scratch mapping %s: %w", s.Mapper, err)
	}

	return nil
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

// execRunnerInput is execRunner with input written on the child's standard input.
func execRunnerInput(ctx context.Context, bin string, args []string, input []byte) ([]byte, error) {
	// #nosec G204 -- as execRunner's.
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = waitDelay
	cmd.Stdin = bytes.NewReader(input)

	out, err := cmd.Output()
	if err == nil {
		return out, nil
	}

	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && len(exitErr.Stderr) > 0 {
		return nil, fmt.Errorf("%s: %w: %s", filepath.Base(bin), err, bounded(lastLine(string(exitErr.Stderr))))
	}

	return nil, fmt.Errorf("%s: %w", filepath.Base(bin), err)
}
