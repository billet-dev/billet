package guestbrowser

import (
	"sync"
	"time"
)

// The bounds of the pictures on their way to one viewer.
const (
	// leastUnconfirmed keeps a line busy: one picture on it, and one behind.
	leastUnconfirmed = 2
	mostUnconfirmed  = 16
	// A confirmation within confirmedSoon of the quickest lately says that the line had room for another
	// picture, and one confirmedLate behind it says that pictures wait on their way.
	confirmedSoon = 50 * time.Millisecond
	confirmedLate = 150 * time.Millisecond
	// quickestFor is how long the quickest confirmation counts once none comes as soon, so a line that became
	// longer is measured again.
	quickestFor = 10 * time.Second
	// silentFor is how long a viewer that confirmed pictures may owe a word while one waits for it, before it is
	// taken for gone: so few are on their way to it that no write would find out. LONG ENOUGH for a person who
	// leaves the page to fetch a code. silentLook is how often that is asked.
	silentFor  = 2 * time.Minute
	silentLook = 15 * time.Second
	// viewerAhead is how many of a viewer's inputs are read ahead of the one being carried out.
	viewerAhead = 128
)

// confirmed is how many pictures one viewer was sent, and how many it said it has. The kernel's buffers and the
// relay's between them take seconds of pictures for a slow line, and whatever comes after those is as late, so no
// more than a few are on their way, and the newest waits here in place of the one before it. A viewer from before
// this says nothing, and is sent every picture that its connection takes.
type confirmed struct {
	mu         sync.Mutex
	sent, seen uint64
	// says is whether it ever confirmed one, and most how many may be unconfirmed.
	says bool
	most uint64
	// heard is when it last confirmed one, or could not be heard.
	heard time.Time
	// unread is that what the viewer says is not being read, so its silence says nothing.
	unread bool
	// at is when each of the last was sent, by its number.
	at [4 * mostUnconfirmed]time.Time
	// quickest is the shortest a confirmation took, or 0 while that is being measured; and asSoon when one last
	// took about as short.
	quickest time.Duration
	asSoon   time.Time
	// grown is the last picture sent before most last grew: what the growth did is seen by those after it.
	grown uint64
	// room says that one more may be sent now.
	room chan struct{}
}

func newConfirmed() *confirmed {
	return &confirmed{most: leastUnconfirmed, room: make(chan struct{}, 1)}
}

// may says whether another picture may be sent.
func (c *confirmed) may() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.mayLocked()
}

func (c *confirmed) mayLocked() bool { return !c.says || c.unread || c.sent-c.seen < c.most }

// silent says whether the viewer has owed its word for silentFor, both since it last gave one and since the picture
// that is owed was sent: ONE ON A SLOW LINE is never silent while it confirms one picture in
// silentFor, however long the others wait behind that.
func (c *confirmed) silent(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return !c.mayLocked() && now.Sub(c.heard) >= silentFor && now.Sub(c.at[(c.seen+1)%uint64(len(c.at))]) >= silentFor
}

// deaf says whether the viewer's confirmations wait unread behind its inputs. THE TIME THEY DID is none of its
// silence.
func (c *confirmed) deaf(unread bool, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.unread, c.heard = unread, now
	c.wakeLocked()
}

func (c *confirmed) wakeLocked() {
	select {
	case c.room <- struct{}{}:
	default:
	}
}

// sends counts a picture about to be written: its viewer may confirm it before its write returns.
func (c *confirmed) sends(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.sent++
	c.at[c.sent%uint64(len(c.at))] = now
}

// has takes the viewer's word that it has n pictures. WHAT IT SAYS IS NEVER MORE than it was sent.
func (c *confirmed) has(n uint64, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	n = min(n, c.sent)
	if n <= c.seen {
		return
	}

	full := c.says && c.sent-c.seen >= c.most

	if c.sent-n < uint64(len(c.at)) {
		c.tookLocked(n, now.Sub(c.at[n%uint64(len(c.at))]), full, now)
	}

	c.seen, c.says, c.heard = n, true, now
	c.wakeLocked()
}

// tookLocked fits how many may be unconfirmed to how long picture n's confirmation took. ONLY ONE THAT WAS HELD UP
// by the number raises it (full), so a page that seldom changes leaves no room for a burst.
func (c *confirmed) tookLocked(n uint64, took time.Duration, full bool, now time.Time) {
	switch {
	case c.quickest == 0 || took < c.quickest:
		c.quickest, c.asSoon = took, now
	case took <= c.quickest+confirmedSoon:
		c.asSoon = now
	case now.Sub(c.asSoon) >= quickestFor:
		// MEASURED WITH THE FEWEST PICTURES on their way: a queue taken for the line's own length would grow
		// each time.
		c.quickest, c.most, c.grown = 0, leastUnconfirmed, c.sent

		return
	}

	switch {
	case took > c.quickest+confirmedLate:
		c.most = max(c.most-1, leastUnconfirmed)
	case full && n > c.grown && took <= c.quickest+confirmedSoon:
		c.most, c.grown = min(c.most+1, mostUnconfirmed), c.sent
	}
}
