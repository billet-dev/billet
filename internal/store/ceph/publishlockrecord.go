package ceph

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
)

// PublishLockRecorder is where a publisher keeps, outside this process, the cookie it takes
// the publish lock under (#1536): Record before the lock is asked for, so a kill between the
// two leaves a record of a lock that may have landed, never a lock with no record; Forget once
// the lock is proved released, or proved never taken. A later process that proves the
// recording one gone removes the lock by its cookie (RemoveDeadPublishLock), rather than every
// publisher refusing for StaleLockAfter.
type PublishLockRecorder struct {
	Record func(cookie string) error
	Forget func(cookie string)
}

// RecordPublishLocks has every publish lock this client takes recorded by r; set before the
// client publishes.
func (c *Client) RecordPublishLocks(r PublishLockRecorder) { c.publishLocks = &r }

// publishCookiePattern is the shape of a cookie TakePublishLock makes, its nonce what makes it
// nobody else's: only such a cookie may be removed by its record.
var publishCookiePattern = regexp.MustCompile(`^billet-import-[A-Za-z0-9._-]+-\d+-[0-9a-f]{16}-\d+$`)

// IsPublishCookie says cookie has the shape a publisher of this package takes the lock under.
func IsPublishCookie(cookie string) bool { return publishCookiePattern.MatchString(cookie) }

// RemoveDeadPublishLock removes the publish lock if Ceph holds it under cookie, whose holder
// the caller has proved gone, answering whether it removed one; a lock held under any other
// cookie is never touched, nor one when the lock cannot be read.
func (c *Client) RemoveDeadPublishLock(ctx context.Context, cookie string) (bool, error) {
	if !IsPublishCookie(cookie) {
		return false, fmt.Errorf("ceph: %q is not a publish lock's cookie", cookie)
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

	for _, entry := range held {
		if entry.ID != cookie {
			continue
		}

		if _, err := c.rbdCmd(ctx, false, noBlocklist("lock", "rm", image, entry.ID, entry.Locker)...); err != nil &&
			!exitedWith(err, 2) {
			return false, fmt.Errorf("ceph: could not remove %s's lock held by a publisher proved gone: %w", image, err)
		}

		// ITS COUNTER GOES TOO, best effort: one left behind is read by nobody once its lock is
		// gone.
		_, _ = c.rbdCmd(ctx, false, "image-meta", "remove", image, heartbeatKey(cookie))

		return true, nil
	}

	return false, nil
}

// recordPublishLock records cookie before the lock is asked for.
func (c *Client) recordPublishLock(cookie string) error {
	if c.publishLocks == nil || c.publishLocks.Record == nil {
		return nil
	}

	if err := c.publishLocks.Record(cookie); err != nil {
		return fmt.Errorf("ceph: record the publish lock this publisher is about to take: %w", err)
	}

	return nil
}

// forgetPublishLock forgets cookie's record once its lock is released or was never taken.
func (c *Client) forgetPublishLock(cookie string) {
	if c.publishLocks != nil && c.publishLocks.Forget != nil {
		c.publishLocks.Forget(cookie)
	}
}
