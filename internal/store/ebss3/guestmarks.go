package ebss3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/deploy"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/durablefile"
)

// GuestVolumesDir is where a self-attaching store marks each cache volume it attaches to
// its own instance, one empty file named for the volume's NVMe serial (#1719). The host's
// udev rule for guest disks (deploy/billet-guest-disks.rules) keeps a device whose serial
// is marked here, and its partitions, from blkid, its /dev/disk links and LVM's and md's
// activation: a cache volume holds what a guest wrote, and the instance's own root is an
// EBS volume too, so nothing but billet's word tells them apart. On persistent storage,
// never /run, because an attachment outlives a reboot and udev probes it at the boot's
// coldplug, before the node runs; at a fixed path, since a udev rule cannot read the
// node's configuration; and under the one state directory such a node may have
// (config.FirecrackerEBSS3StateDir), which every node unit, old or new, packaged or the
// role's, makes writable under ProtectSystem=strict, so a rollout that replaces the binary
// alone still marks.
const GuestVolumesDir = config.FirecrackerEBSS3StateDir + "/guest-volumes"

// GuestDisksRulePaths are where the guest-disks rule may be installed, in the order udev
// reads a file name: /etc's overrides /run's, which overrides the package's in /usr/lib.
var GuestDisksRulePaths = []string{
	"/etc/udev/rules.d/59-billet-guest-disks.rules",
	"/run/udev/rules.d/59-billet-guest-disks.rules",
	"/usr/lib/udev/rules.d/59-billet-guest-disks.rules",
}

// ebsRuleLine is the shipped rule's line for a marked EBS volume, which an installed rule
// must hold whole: a line edited, moved under another guard or left behind a GOTO that
// skips it is not this one.
// Empty when the shipped rule has none, which RuleReadsMarks refuses and a test forbids.
var ebsRuleLine = func() string {
	for line := range strings.Lines(deploy.GuestDisksRules) {
		if strings.HasPrefix(line, `KERNEL=="nvme*"`) {
			return strings.TrimSpace(line)
		}
	}

	return ""
}()

// RuleReadsMarks reports whether the guest-disks rule udev reads (the first of paths that
// exists) holds the shipped line that reads GuestVolumesDir, and which file that is. A
// file masked by a link to /dev/null reads nothing; none at all reads nothing; one that
// could not be read is an error, never no.
func RuleReadsMarks(paths []string) (bool, string, error) {
	if ebsRuleLine == "" {
		return false, "", errors.New("ebs-s3: this billet's guest-disks rule has no line for an EBS volume")
	}

	for _, path := range paths {
		body, err := os.ReadFile(path)

		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return false, path, err
		}

		for line := range strings.Lines(string(body)) {
			if strings.TrimSpace(line) == ebsRuleLine {
				return true, path, nil
			}
		}

		return false, path, nil
	}

	return false, "", nil
}

// guestDisksRuleSettle is how long the rule's file must have stood unchanged before a
// change event is sent under it: udevd reads a changed rule at an event that comes after
// its own check for one, which the package's install does not ask for, so an event sent
// in the same second may still run the rules it replaced.
const guestDisksRuleSettle = 10 * time.Second

// ruleReadsMarksSettled is RuleReadsMarks for a change event about to be sent at now: a
// rule that reads the marks but changed within guestDisksRuleSettle is could-not-tell.
func ruleReadsMarksSettled(paths []string, now time.Time) (bool, error) {
	reads, path, err := RuleReadsMarks(paths)
	if err != nil || !reads {
		return reads, err
	}

	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	if age := now.Sub(info.ModTime()); age < guestDisksRuleSettle {
		return false, fmt.Errorf("%s changed %s ago, sooner than udev is known to have read it", path,
			age.Round(time.Second))
	}

	return true, nil
}

// guestMarks marks the cache volumes a store attaches, in dir. The zero value marks
// nothing and refuses every write, so a store built without a directory never writes
// into its working directory.
type guestMarks struct {
	dir string
}

// serialOf is the serial an EBS volume's NVMe device reports: its id without the dash
// ("vol0037520decafda6ab" for vol-0037520decafda6ab, measured 2026-11-09).
func serialOf(volume string) string { return strings.Replace(volume, "-", "", 1) }

// volumeOf is the volume a serial names, or false for a name that is not one.
func volumeOf(serial string) (string, bool) {
	rest, ok := strings.CutPrefix(serial, "vol")
	if !ok || rest == "" || strings.ContainsAny(rest, "-/.") {
		return "", false
	}

	return "vol-" + rest, true
}

var errNoMarksDir = errors.New("ebs-s3: no directory to mark cache volumes in")

// mark records volume durably. It is written before the volume is attached, so the
// first event udev sends for its device already finds it.
func (g guestMarks) mark(volume string) error {
	if g.dir == "" {
		return errNoMarksDir
	}

	var install durablefile.Installer

	if err := install.MkdirAll(g.dir, 0o700); err != nil {
		return fmt.Errorf("ebs-s3: make %s: %w", g.dir, err)
	}

	if _, err := install.Install(g.dir, serialOf(volume), 0o600, func(io.Writer) error { return nil }); err != nil {
		return fmt.Errorf("ebs-s3: mark cache volume %s for the host's udev rule: %w", volume, err)
	}

	return nil
}

// unmark removes volume's mark; a mark already gone is done. Only a proof that the
// volume is off this instance may ask it.
func (g guestMarks) unmark(volume string) error {
	if g.dir == "" {
		return errNoMarksDir
	}

	dir, err := os.OpenRoot(g.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("ebs-s3: open %s: %w", g.dir, err)
	}
	defer dir.Close()

	err = dir.Remove(serialOf(volume))

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("ebs-s3: remove cache volume %s's mark: %w", volume, err)
	}

	var install durablefile.Installer

	if err := install.SyncDirectory(g.dir); err != nil {
		return fmt.Errorf("ebs-s3: flush %s: %w", g.dir, err)
	}

	return nil
}

// unmarkStale removes volume's mark only if it is still the one marked at: an attach
// that marked the volume again since replaced it, and keeps it. The caller's queue lock
// orders it against this process's attaches alone; one node process runs a host's store,
// under its deployment lock.
func (g guestMarks) unmarkStale(volume string, at time.Time) error {
	if g.dir == "" {
		return errNoMarksDir
	}

	dir, err := os.OpenRoot(g.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("ebs-s3: open %s: %w", g.dir, err)
	}
	defer dir.Close()

	info, err := dir.Lstat(serialOf(volume))

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("ebs-s3: read cache volume %s's mark: %w", volume, err)
	case !info.ModTime().Equal(at):
		return nil
	}

	return g.unmark(volume)
}

// marked lists the marked volumes and when each was marked. A directory that does not
// exist marks none; one that cannot be read is an error, never none.
func (g guestMarks) marked() (map[string]time.Time, error) {
	if g.dir == "" {
		return nil, errNoMarksDir
	}

	entries, err := os.ReadDir(g.dir)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return map[string]time.Time{}, nil
	case err != nil:
		return nil, fmt.Errorf("ebs-s3: list the cache volumes marked in %s: %w", g.dir, err)
	}

	out := make(map[string]time.Time, len(entries))

	for _, e := range entries {
		volume, ok := volumeOf(e.Name())
		if !ok || durablefile.IsStagingName(e.Name()) {
			continue
		}

		info, err := e.Info()

		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return nil, fmt.Errorf("ebs-s3: read the mark %s: %w", e.Name(), err)
		}

		out[volume] = info.ModTime()
	}

	return out, nil
}

// UnmarkedAttachments answers the cache volumes EC2 says are attached to host and are
// this store's but carry no mark in GuestVolumesDir: devices the host's udev reads as
// its own. EC2's answer decides which volumes count, never the marks alone; an answer
// that could not be read is an error, never none. `billet check` asks it.
func (s Store) UnmarkedAttachments(ctx context.Context, host Host) ([]string, error) {
	api, ok := s.blocks.(*ebsAPI)
	if !ok {
		return nil, errors.New("ebs-s3: asking which cache volumes are attached needs the EC2 client")
	}

	return unmarkedOn(ctx, api, guestMarks{dir: GuestVolumesDir}, host.InstanceID)
}

func unmarkedOn(ctx context.Context, api attachAPI, marks guestMarks, instance string) ([]string, error) {
	attached, err := api.AttachedTo(ctx, instance)
	if err != nil {
		return nil, fmt.Errorf("ebs-s3: list the cache volumes attached to %s: %w", instance, err)
	}

	marked, err := marks.marked()
	if err != nil {
		return nil, err
	}

	var unmarked []string

	// A DETACH FINISHING BETWEEN THE TWO READS removes its mark after the listing named
	// the volume, so each one the listing names unmarked is asked of EC2 again and its
	// mark read again: only a volume still attached here and still unmarked is one.
	for volume := range attached {
		if _, ok := marked[volume]; ok {
			continue
		}
		attachment, found, err := api.Attachment(ctx, volume)
		if err != nil {
			return nil, fmt.Errorf("ebs-s3: ask where cache volume %s is attached: %w", volume, err)
		}
		if !found || attachment.Instance != instance {
			continue
		}
		again, err := marks.marked()
		if err != nil {
			return nil, err
		}
		if _, ok := again[volume]; !ok {
			unmarked = append(unmarked, volume)
		}
	}

	slices.Sort(unmarked)

	return unmarked, nil
}
