package ceph

import (
	"context"
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// deviceNumber is the device number of the block device at path, a test's to stand in:
// an error for a path that is no block device.
var deviceNumber = func(path string) (uint64, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, err
	}

	if st.Mode&unix.S_IFMT != unix.S_IFBLK {
		return 0, fmt.Errorf("%s is not a block device", path)
	}

	return uint64(st.Rdev), nil //nolint:unconvert,nolintlint // Rdev is int32 on darwin, uint64 on linux
}

// ProveRootDevice answers nil when rdev is the device number of the one mapping of the
// root clone name's head, from the kernel's table now (#1554). No mapping, more than one, a
// row that does not say whose it is, a snapshot's, or a device numbered otherwise is an
// error: a forced unmap is only ever asked of the device a node holds for that clone.
func (c *Client) ProveRootDevice(ctx context.Context, name string, rdev uint64) error {
	_, err := c.heldRootDevice(ctx, name, rdev)

	return err
}

// heldRootDevice is the device path of the one mapping of name's head, proved numbered rdev.
func (c *Client) heldRootDevice(ctx context.Context, name string, rdev uint64) (string, error) {
	if err := checkCloneName(name); err != nil {
		return "", err
	}

	rows, incomplete, err := c.cacheMappings(ctx, name)
	if err != nil {
		return "", err
	}

	if err := c.rowsDeclared(ctx, rows); err != nil {
		return "", err
	}

	if incomplete {
		return "", fmt.Errorf("ceph: %s listed a mapped device without its pool and image, so which maps %s "+
			"could not be told", c.bin, name)
	}

	if len(rows) != 1 || rows[0].Snap != "-" || rows[0].Device == "" {
		return "", fmt.Errorf("ceph: %s is mapped %d time(s), not once by its head, so the device held for it "+
			"is not proved its own", name, len(rows))
	}

	got, err := deviceNumber(rows[0].Device)
	if err != nil {
		return "", fmt.Errorf("ceph: read the device number of %s, which maps %s: %w", rows[0].Device, name, err)
	}

	if got != rdev {
		return "", fmt.Errorf("ceph: %s, which maps %s now, is device %d, not the %d held for it", rows[0].Device,
			name, got, rdev)
	}

	return rows[0].Device, nil
}

// DiscardRootHeld discards the root clone name whose one mapping the caller holds open as
// rdev, without writing back what the host caches for it (#1554): proved again, unmapped
// with `-o force` (which fails what is in flight and drops the dirty pages of a disk nothing
// reads again), then moved to the trash as DiscardRoot moves one. A proof it cannot make
// unmaps nothing. Called only once the VMM that wrote it is proved gone.
func (c *Client) DiscardRootHeld(ctx context.Context, name string, rdev uint64) error {
	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it removes are answered by the cluster
	// it began on, or nothing is removed.
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return pinErr
	}

	device, err := c.heldRootDevice(ctx, name, rdev)
	if err != nil {
		return err
	}

	// BY THE KERNEL'S OWN TABLE TOO, which refuses what it cannot read where rbd's listing leaves it out: a
	// second mapping of the name, another cluster's among them, is one the force could land on (#2394).
	heads, err := c.clusterMappings(ctx, name)
	if err != nil {
		return err
	}

	if len(heads) != 1 || "/dev/rbd"+heads[0].id != device {
		return fmt.Errorf("ceph: the kernel maps %s %d time(s), not once as %s, so none is unmapped forced", name,
			len(heads), device)
	}

	// NOT KILLED BY ITS CALLER'S CANCELLATION, as unmapDevice's is not: a signal partway
	// leaves the image's lock with the host's kernel client.
	// BY THE IMAGE, NEVER THE DEVICE'S NAME, which another image could be given between the
	// proof and the unmap: the force then lands on this clone or nowhere.
	spec := c.cfg.CachePool + "/" + name
	if err := c.rbdCmdWithin(context.WithoutCancel(ctx), MapTimeout, "device", "unmap", "-o", "force",
		spec); err != nil {
		return fmt.Errorf("ceph: unmap %s (%s) forced: %w", spec, device, err)
	}

	if err := c.removeClone(ctx, name); err != nil {
		return errors.Join(fmt.Errorf("ceph: %s was unmapped and is still in the pool", name), err)
	}

	return nil
}
