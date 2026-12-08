package thinpool

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The partition labels a prepared drive carries; udev links each under
// /dev/disk/by-partlabel, which a node's configuration names.
const (
	MetadataLabel = "billet-thin-metadata"
	DataLabel     = "billet-thin-data"
)

// byPartLabel is where udev links a partition by its label.
var byPartLabel = "/dev/disk/by-partlabel"

// Metadata sizes, in MiB: dm-thin's metadata device is at most 16 GiB, and a
// 64 KiB block's mapping costs tens of bytes, so 1/256 of the drive is generous up
// to that ceiling and never under a working floor.
const (
	minMetadataMiB = 256
	maxMetadataMiB = 16 << 10
)

// Prepared is a drive PrepareDrive gave to a pool: its two partitions by kernel
// path, which the pool is formatted on, and the stable links a configuration names.
type Prepared struct {
	Metadata, Data         string
	MetadataLink, DataLink string
	// DiskSeq is the drive's diskseq, which the format checks again first.
	DiskSeq string
}

// PrepareDrive gives the whole, blank drive the kernel calls name to a pool: it
// proves the drive blank (ProveBlank), writes a GPT with a metadata and a data
// partition labelled MetadataLabel and DataLabel, waits for udev, and answers the
// two partitions, each identified by its label as blkid reads it on this drive, and
// the links udev made, each proved to name its partition. It erases the drive; it
// never formats the pool.
//
// BY KERNEL NAME, NEVER BY A PATH IT IS GIVEN: a symlink retargeted between a
// caller's confirmation and the write would otherwise erase another drive, and a
// by-partlabel link udev reassigns after the check would aim the format elsewhere,
// so the format goes to the kernel paths and the links are only printed.
func PrepareDrive(ctx context.Context, run Runner, name string) (Prepared, error) {
	node := filepath.Join(devRoot, name)

	// ONE ATTACHMENT OF THE DRIVE THROUGHOUT: its diskseq read before the proof and
	// checked again before parted writes, so a drive attached under the same name
	// meanwhile is never the one erased.
	seq, err := DiskSeq(name)
	if err != nil {
		return Prepared{}, err
	}

	disk, err := ProveBlank(ctx, run, node)
	if err != nil {
		return Prepared{}, err
	}

	if disk != name {
		return Prepared{}, fmt.Errorf("thinpool: %s is %s, not %s", node, disk, name)
	}

	out, err := run(ctx, "blockdev", "--getsize64", node)
	if err != nil {
		return Prepared{}, fmt.Errorf("thinpool: read the size of %s: %w", disk, err)
	}

	size, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil || size <= 0 {
		return Prepared{}, fmt.Errorf("thinpool: blockdev answered %q for the size of %s", out, disk)
	}

	metaMiB := min(max(size>>20/256, minMetadataMiB), maxMetadataMiB)
	if size>>20 < 4*(metaMiB+1) {
		return Prepared{}, fmt.Errorf("thinpool: %s holds %d MiB, too little for a pool", disk, size>>20)
	}

	if err := SameAttachment(name, seq); err != nil {
		return Prepared{}, err
	}

	// MEASURED with GNU parted 3.6: these arguments write a GPT whose two partitions
	// udev links under /dev/disk/by-partlabel by their names.
	end := strconv.FormatInt(metaMiB+1, 10) + "MiB"
	if _, err := run(ctx, "parted", "--script", node, "mklabel", "gpt",
		"mkpart", MetadataLabel, "1MiB", end, "mkpart", DataLabel, end, "100%"); err != nil {
		return Prepared{}, fmt.Errorf("thinpool: partition %s: %w", disk, err)
	}

	if _, err := run(ctx, "udevadm", "settle"); err != nil {
		return Prepared{}, fmt.Errorf("thinpool: wait for udev to see %s's partitions: %w", disk, err)
	}

	// THE KERNEL READS THE TABLE ITSELF, so each partition carries its name in its uevent
	// (PARTNAME), which billet-guest-disks.rules keeps the data partition from udev's probe by
	// (#1719): parted tells the kernel of its partitions through BLKPG, which carries no name
	// (measured on kernel 7.0 on 2026-12-06), and systemd 259 re-reads a GPT drive's table
	// without asking the kernel to, so until the drive's next attach the rule would miss it.
	// Asked again while udev, which probes a drive whose table was just written, holds it.
	if err := rereadTable(ctx, run, node); err != nil {
		return Prepared{}, fmt.Errorf("thinpool: have the kernel read %s's partition table: %w; %s is partitioned "+
			"now, so wipe it (wipefs --all) before preparing it again", disk, err, disk)
	}

	if _, err := run(ctx, "udevadm", "settle"); err != nil {
		return Prepared{}, fmt.Errorf("thinpool: wait for udev to see %s's partitions: %w", disk, err)
	}

	parts, err := partitions(disk)
	if err != nil {
		return Prepared{}, err
	}

	if len(parts) != 2 {
		return Prepared{}, fmt.Errorf("thinpool: %s holds partitions %v after partitioning, not two", disk, parts)
	}

	byLabel := map[string]string{}

	for _, part := range parts {
		fields, _, err := blkid(ctx, run, part)
		if err != nil {
			return Prepared{}, err
		}

		byLabel[fields["PART_ENTRY_NAME"]] = part
	}

	var p Prepared

	for _, want := range []struct {
		label      string
		path, link *string
	}{{MetadataLabel, &p.Metadata, &p.MetadataLink}, {DataLabel, &p.Data, &p.DataLink}} {
		part, ok := byLabel[want.label]
		if !ok {
			return Prepared{}, fmt.Errorf("thinpool: no partition of %s carries the label %s", disk, want.label)
		}

		// AND THE KERNEL NAMES IT SO, which is what the guest-disks rule matches (#1719).
		name, err := partName(disk, part)
		if err != nil {
			return Prepared{}, err
		}

		if name != want.label {
			return Prepared{}, fmt.Errorf("thinpool: the kernel names %s's partition %s %q, not %s, so the host's "+
				"udev would read what guests write to it (#1719); %s is partitioned now, so wipe it (wipefs --all) "+
				"before preparing it again", disk, part, name, want.label, disk)
		}

		// THE LINK MUST NAME THIS PARTITION: another drive carrying the label would
		// take it, and a configuration naming it would point the node at that drive.
		link := filepath.Join(byPartLabel, want.label)

		linked, err := kernelName(link)
		if err != nil {
			return Prepared{}, err
		}

		if linked != part {
			return Prepared{}, fmt.Errorf("thinpool: %s names %s, not %s's %s; another drive carries the label",
				link, linked, disk, part)
		}

		*want.path = filepath.Join(devRoot, part)
		*want.link = link
	}

	if err := SameAttachment(name, seq); err != nil {
		return Prepared{}, err
	}

	p.DiskSeq = seq

	return p, nil
}

// SameAttachment refuses a drive whose diskseq is no longer seq: another drive
// attached under its name.
func SameAttachment(drive, seq string) error {
	now, err := DiskSeq(drive)
	if err != nil {
		return err
	}

	if now != seq {
		return fmt.Errorf("thinpool: %s is another attachment now (diskseq %s, not %s)", drive, now, seq)
	}

	return nil
}

// rereadAttempts and rereadPause bound rereadTable: something that opens a drive whose table was
// just written (udisksd's probe) makes a re-read answer busy for as long as it holds a
// partition. A guess, five seconds, not a measurement: a re-read refused that long fails the
// preparation, which says so.
var (
	rereadAttempts = 25
	rereadPause    = 200 * time.Millisecond
)

// rereadTable has the kernel read node's partition table itself (BLKRRPART), asked again while
// it answers busy, for at most rereadAttempts tries; any other answer fails at once.
func rereadTable(ctx context.Context, run Runner, node string) error {
	var err error

	for range rereadAttempts {
		if _, err = run(ctx, "blockdev", "--rereadpt", node); err == nil {
			return nil
		}

		if !strings.Contains(strings.ToLower(err.Error()), "busy") {
			return err
		}

		timer := time.NewTimer(rereadPause)
		select {
		case <-ctx.Done():
			timer.Stop()

			return errors.Join(err, ctx.Err())
		case <-timer.C:
		}
	}

	return err
}

// partName is the name the kernel gives disk's partition part (PARTNAME in its uevent), or
// empty for one it gives none. A uevent that cannot be read is an error.
func partName(disk, part string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(sysfsRoot, "class", "block", disk, part, "uevent"))
	if err != nil {
		return "", fmt.Errorf("thinpool: read the kernel's name for %s: %w", part, err)
	}

	for _, line := range strings.Split(string(raw), "\n") {
		if name, ok := strings.CutPrefix(line, "PARTNAME="); ok {
			return name, nil
		}
	}

	return "", nil
}
