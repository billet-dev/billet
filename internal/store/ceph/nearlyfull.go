package ceph

import (
	"context"
	"sync"
	"time"
)

// A pool nearly full is cleared at the jobs' cost, since one that fills costs every job its cache:
// eviction holds the cache lock longer at a time (evictionHoldLimit), and a purge deletes without
// waiting for the host's disks to be quiet. It begins at nearlyFullFrom and lasts until a reading
// finds the pool below its threshold.
//
// READ WHERE IT DECIDES SOMETHING, before a hold and before a deletion on busy disks, never by a timer
// of its own: between those it changes nothing, and only the line that says it ended comes later.
//
// ONLY THE TWO TOGETHER ARE ENOUGH: on the reference deployment on 2026-12-24 clearing had to make about 400
// GiB an hour of room, and short holds or a purge that waits each allow about that much alone.
const (
	// nearlyFullMargin is how far past the threshold it begins, where the ceiling leaves twice that.
	nearlyFullMargin = 0.05
	// nearlyFullLook is how often the fill is read again to decide it, so how late it can end.
	nearlyFullLook = 15 * time.Second
	// nearlyFullUnread is how long it lasts past the last reading of the fill: pressure is never assumed.
	nearlyFullUnread = time.Minute
	// evictionHoldLimit is how long eviction holds the cache lock at a time meanwhile, finishing the
	// removal in hand: well inside the minute a job gives its store.
	evictionHoldLimit = 5 * time.Second
)

// nearlyFull is whether this client clears its pool so, and what it did since it began.
type nearlyFull struct {
	// looking is held by the one caller that reads the fill; the others go by what was last read.
	looking sync.Mutex

	mu     sync.Mutex
	on     bool
	looked time.Time
	read   time.Time
	last   PoolReading

	began time.Time
	first PoolReading
	// unwaited are the images a purge deleted while the disks were busy, and evicted the generations
	// eviction removed.
	unwaited, evicted int
}

// nearlyFullFrom is the fill at which the pool counts as nearly full: nearlyFullMargin past threshold,
// or halfway from it to the ceiling where that is less, so at the threshold itself where Ceph's
// nearfull set it.
func nearlyFullFrom(threshold float64, reading PoolReading) float64 {
	ceiling := 1.0
	if reading.CeilingRead {
		ceiling = min(ceiling, reading.Ceiling)
	}

	return threshold + min(nearlyFullMargin, max(ceiling-threshold, 0)/2)
}

// clearsNearlyFull reports whether the pool is being cleared as nearly full, by the last reading.
func (c *Client) clearsNearlyFull() bool {
	c.nearlyFull.mu.Lock()
	defer c.nearlyFull.mu.Unlock()

	return c.nearlyFull.on
}

// lookNearlyFull is clearsNearlyFull after reading the fill again, where nearlyFullLook has passed.
// It runs Ceph commands, so never under the cache lock.
func (c *Client) lookNearlyFull(ctx context.Context) bool {
	n := &c.nearlyFull
	if !n.looking.TryLock() {
		return c.clearsNearlyFull()
	}
	defer n.looking.Unlock()

	n.mu.Lock()
	due := n.looked.IsZero() || c.now().Sub(n.looked) >= nearlyFullLook ||
		n.on && c.now().Sub(n.read) >= nearlyFullUnread
	n.mu.Unlock()
	if !due {
		return c.clearsNearlyFull()
	}

	// WHAT IT WAS REFUSED IS JUDGED TOO, by how long the fill has gone unread.
	_, err := c.judgedFill(ctx)
	on := c.clearsNearlyFull()
	if err != nil && ctx.Err() == nil {
		c.lockLog().Info("could not read the cache pool's fill between two steps of clearing it", "error", err,
			"nearly_full", on)
	}

	return on
}

// judgedFill is PoolFill, whose answer begins or ends the level.
func (c *Client) judgedFill(ctx context.Context) (PoolReading, error) {
	asked := c.now()
	reading, err := c.PoolFill(ctx)
	if err != nil {
		c.fillUnread(ctx, err)
	} else {
		c.judgeNearlyFull(asked, reading)
	}

	return reading, err
}

// judgeNearlyFull begins or ends it by a reading of the fill asked for then, and says so once each. One
// asked for before the last is passed over, though it ended after it.
func (c *Client) judgeNearlyFull(asked time.Time, reading PoolReading) {
	n := &c.nearlyFull
	n.mu.Lock()
	defer n.mu.Unlock()

	if asked.Before(n.read) {
		return
	}
	now, threshold := c.now(), c.threshold(reading)
	n.looked, n.read, n.last = asked, asked, reading

	switch from := nearlyFullFrom(threshold, reading); {
	case n.on && reading.Fill < threshold:
		c.endNearlyFull("the pool is below its threshold")
	case !n.on && reading.Fill >= from:
		n.on, n.began, n.first, n.unwaited, n.evicted = true, now, reading, 0, 0
		c.lockLog().Warn("the site's cache pool is nearly full, so until it is below its threshold eviction holds "+
			"the cache lock longer at a time and the trash is purged without waiting for the host's disks to be "+
			"quiet, which can slow jobs' disks", "fill", reading.Fill, "from", from, "threshold", threshold)
	}
}

// fillUnread ends it once the fill has gone unread for nearlyFullUnread.
func (c *Client) fillUnread(ctx context.Context, err error) {
	n := &c.nearlyFull
	n.mu.Lock()
	defer n.mu.Unlock()

	// A STOP IS NO READING THAT FAILED.
	if ctx.Err() != nil {
		return
	}
	n.looked = c.now()
	if n.on && c.now().Sub(n.read) >= nearlyFullUnread {
		c.endNearlyFull("the pool's fill could not be read: " + err.Error())
	}
}

// endNearlyFull is called with mu held.
func (c *Client) endNearlyFull(reason string) {
	n := &c.nearlyFull
	n.on = false

	said := []any{"reason", reason, "lasted", c.now().Sub(n.began).Round(time.Second), "evicted", n.evicted,
		"deleted_on_busy_disks", n.unwaited, "fill_before", n.first.Fill, "fill", n.last.Fill}
	if n.first.StoredRead && n.last.StoredRead {
		said = append(said, "stored_before", n.first.Stored, "stored", n.last.Stored)
	}
	c.lockLog().Warn("the site's cache pool is no longer cleared as nearly full: eviction holds the cache lock "+
		"briefly and the purge waits for quiet disks again", said...)
}

// noteUnwaited counts an image a purge deleted though the disks were busy, noteEvicted what a pass removed.
func (c *Client) noteUnwaited() {
	c.nearlyFull.mu.Lock()
	defer c.nearlyFull.mu.Unlock()

	c.nearlyFull.unwaited++
}

func (c *Client) noteEvicted(removed int) {
	c.nearlyFull.mu.Lock()
	defer c.nearlyFull.mu.Unlock()

	c.nearlyFull.evicted += removed
}
