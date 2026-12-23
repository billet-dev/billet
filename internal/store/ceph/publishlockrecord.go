package ceph

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sync/atomic"
)

// PublishLockRecorder is where a publisher keeps, outside this process, the cookie it takes
// the publish lock under and the heads it maps for writing under it (#1536): Record before the
// lock is asked for, so a kill between the two leaves a record of a lock that may have landed,
// never a lock with no record, with the store the lock is in (publishStore), since another's has no
// such cookie whatever became of it (#2394); Wrote before a head is mapped; Forget once the lock is proved
// released, or proved never taken. A later process that proves the recording one gone removes
// the lock by its cookie (RemoveDeadPublishLock), once the heads it wrote are proved unmapped
// here, rather than every publisher refusing for StaleLockAfter.
type PublishLockRecorder struct {
	Record func(cookie, store string) error
	Wrote  func(cookie, image string) error
	Forget func(cookie string)
}

// processPublishLocks is the recorder of every client of this process that has none of its own.
var processPublishLocks atomic.Pointer[PublishLockRecorder]

// RecordProcessPublishLocks has every client of this process record the publish locks it takes
// with r, nil for none: the records are the process's, whose end is what a later process proves.
func RecordProcessPublishLocks(r *PublishLockRecorder) { processPublishLocks.Store(r) }

// RecordingProcessPublishLocks says this process has a recorder for its publish locks: a test's
// question, since a recorder is held by its caller's count.
func RecordingProcessPublishLocks() bool { return processPublishLocks.Load() != nil }

// RecordPublishLocks has every publish lock this client takes recorded by r; set before the
// client publishes.
func (c *Client) RecordPublishLocks(r PublishLockRecorder) { c.publishLocks = &r }

func (c *Client) publishLockRecorder() *PublishLockRecorder {
	if c.publishLocks != nil {
		return c.publishLocks
	}

	return processPublishLocks.Load()
}

// publishCookiePattern is the shape of a cookie TakePublishLock makes, its nonce what makes it
// nobody else's: only such a cookie may be removed by its record.
var publishCookiePattern = regexp.MustCompile(`^billet-import-[A-Za-z0-9._-]+-\d+-[0-9a-f]{16}-\d+$`)

// IsPublishCookie says cookie has the shape a publisher of this package takes the lock under.
func IsPublishCookie(cookie string) bool { return publishCookiePattern.MatchString(cookie) }

// RemoveDeadPublishLock removes the publish lock if Ceph holds it under cookie, whose holder
// the caller has proved gone, answering whether it removed one. Each head the holder recorded
// writing (wrote) that is still mapped on this host is unmapped first, since a dead import's
// writes queued in the kernel land whenever the cluster answers, and an unmap that succeeds is
// what proves them landed; one that does not keeps the lock. A lock held under any other cookie
// is never touched, nor one when the lock cannot be read. store is the one the record names, "" for a
// record that names none: a client of another answers ErrStoreElsewhere, having asked nothing about the
// lock, whose absence there says nothing of it.
func (c *Client) RemoveDeadPublishLock(ctx context.Context, cookie, store string, wrote []string) (bool, error) {
	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it removes are answered by the cluster
	// it began on, or nothing is removed.
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return false, pinErr
	}

	if !IsPublishCookie(cookie) {
		return false, fmt.Errorf("ceph: %q is not a publish lock's cookie", cookie)
	}

	if here := c.publishStore(ctx); store != "" && store != here {
		return false, storeElsewhere{found: here, expected: store, why: "the publish lock was taken"}
	}

	image := c.cfg.ImagePool + "/" + LockImageName

	out, err := c.rbdCmd(ctx, true, "lock", "ls", image)
	if exitedWith(err, 2) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("ceph: could not read %s's lockers: %w", image, err)
	}

	var held []lockEntry
	if err := json.Unmarshal(out, &held); err != nil {
		return false, fmt.Errorf("ceph: %s did not list the lockers of %s as json", c.bin, image)
	}

	i := slices.IndexFunc(held, func(e lockEntry) bool { return e.ID == cookie })
	if i < 0 {
		return false, nil
	}

	if err := c.unmapDeadHeads(ctx, wrote); err != nil {
		return false, err
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("lock", "rm", image, held[i].ID, held[i].Locker)...); err != nil {
		if exitedWith(err, 2) {
			return false, nil
		}

		return false, fmt.Errorf("ceph: could not remove %s's lock held by a publisher proved gone: %w", image, err)
	}

	// ITS COUNTER GOES TOO, best effort: one left behind is read by nobody once its lock is
	// gone.
	if _, rmErr := c.rbdCmd(ctx, false, "image-meta", "remove", image, heartbeatKey(cookie)); rmErr != nil {
		_ = rmErr
	}

	return true, nil
}

// publishStore names where the publish lock of ctx's operation is: its cluster and the image pool.
func (c *Client) publishStore(ctx context.Context) string {
	return "ceph:" + c.clusterOf(ctx) + "/" + c.cfg.ImagePool
}

// unmapDeadHeads unmaps every head of the image pool named in wrote that this host maps,
// answering an error unless each is proved unmapped.
func (c *Client) unmapDeadHeads(ctx context.Context, wrote []string) error {
	if len(wrote) == 0 {
		return nil
	}

	out, err := c.rbdCmd(ctx, true, "device", "list")
	if err != nil {
		return fmt.Errorf("ceph: could not tell whether a dead publisher's head is still mapped: %w", err)
	}

	var devices []mappedDevice
	if err := json.Unmarshal(trimSpace(out), &devices); err != nil || devices == nil {
		return fmt.Errorf("ceph: %s did not answer with a json device list; is it the rbd command?", c.bin)
	}

	devices = slices.DeleteFunc(devices, func(d mappedDevice) bool {
		return d.Pool != c.cfg.ImagePool || d.Snap != "-" || d.Namespace != "" || d.Device == "" ||
			!slices.Contains(wrote, d.Name)
	})

	if devices, err = c.ofThisCluster(ctx, devices); err != nil {
		return fmt.Errorf("ceph: could not tell whether a dead publisher's head is still mapped: %w", err)
	}

	for _, d := range devices {
		if err := c.unmapDevice(ctx, d.Device, d.Name); err != nil {
			return fmt.Errorf("ceph: a dead publisher's head %s is still mapped at %s and could not be unmapped, "+
				"so its writes may still land; its lock is kept: %w", d.Name, d.Device, err)
		}
	}

	// PROVED BY THE KERNEL'S OWN TABLE, since rbd's listing leaves out a device it could not read.
	for _, image := range wrote {
		heads, err := c.kernelMapped(c.cfg.ImagePool, image, "-")
		if err != nil {
			return fmt.Errorf("ceph: could not tell whether a dead publisher's head is still mapped: %w", err)
		}

		for _, h := range heads {
			left, err := c.ofThisCluster(ctx, []mappedDevice{{ID: h.id}})
			if err != nil {
				return fmt.Errorf("ceph: could not tell whether a dead publisher's head is still mapped: %w", err)
			}

			if len(left) > 0 {
				return fmt.Errorf("ceph: a dead publisher's head %s is still mapped at /dev/rbd%s, so its writes may "+
					"still land; its lock is kept", image, h.id)
			}
		}
	}

	return nil
}

// recordPublishLock records cookie before the lock is asked for, answering the recorder that
// holds it, nil for none. A record that cannot be written is the recorder's to say, and the
// lock is taken unrecorded, as every lock was before records: with no record, nothing removes it
// early, and only the stale bound recovers it.
func (c *Client) recordPublishLock(ctx context.Context, cookie string) *PublishLockRecorder {
	r := c.publishLockRecorder()
	if r == nil || r.Record == nil {
		return nil
	}

	if err := r.Record(cookie, c.publishStore(ctx)); err != nil {
		return nil
	}

	return r
}

// recordWrite records, before image's head is mapped for writing, that the lock's holder writes
// it, with the recorder its lock was recorded by: a record that names no head it mapped would
// let a later process remove its lock without unmapping it, so a write that cannot be recorded
// refuses the import.
func (l *PublishLock) recordWrite(image string) error {
	if l.recorder == nil || l.recorder.Wrote == nil {
		return nil
	}

	if err := l.recorder.Wrote(l.cookie, image); err != nil {
		return fmt.Errorf("ceph: record the head this publisher is about to write: %w", err)
	}

	return nil
}

// forgetRecord forgets the lock's record once it is released, or was proved never taken.
func forgetRecord(r *PublishLockRecorder, cookie string) {
	if r != nil && r.Forget != nil {
		r.Forget(cookie)
	}
}
