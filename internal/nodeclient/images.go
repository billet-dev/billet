package nodeclient

import (
	"slices"
	"sync"
	"time"
)

// DefaultImagesEvery is how often a node that has not said it holds every guest image its
// plane asked about reads its store again (#1544): an import ends at a moment nothing
// announces, and each read is one question of the store per image asked.
const DefaultImagesEvery = 30 * time.Second

// DefaultGainWait is how long a gain waits for a moment with nothing in flight before the
// node stops taking work to register it: a minute of placement it is not yet given, against
// the few seconds its in-flight launches and destroys hold it.
const DefaultGainWait = time.Minute

// imagesReadBound is the longest one read of a node's guest images may take: a store that
// has not answered by then could not tell, and is asked again ImagesEvery after.
const imagesReadBound = 2 * time.Minute

// guestImages is which guest images this process's registrations say it holds, of those
// its plane asked about, and whether its store was ever read: one record every
// registration reads, whichever path sends it.
//
// IT ONLY GROWS: an image once held stays said. A node whose last generation of one was
// reaped is placed its work and fails its launch as before #1544, which the reaper's own
// rule (it never removes the generation `@verified` resolves to) makes a node that was
// broken already.
type guestImages struct {
	mu    sync.Mutex
	held  []string
	known bool
}

// get is what a registration says now: the images held and whether the store was read.
func (g *guestImages) get() ([]string, bool) {
	if g == nil {
		return nil, false
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	return slices.Clone(g.held), g.known
}

// missing reports whether the store was never read, or an image asked about is not among
// those held: what is worth reading the store again for.
func (g *guestImages) missing(asked []string) bool {
	if g == nil {
		return false
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if !g.known {
		return true
	}

	return slices.ContainsFunc(asked, func(name string) bool { return !slices.Contains(g.held, name) })
}

// gain takes a reading of the store into what is published, answering whether it added
// anything: the first reading, or an image not held before.
func (g *guestImages) gain(read []string) bool {
	if g == nil {
		return false
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	gained := !g.known
	g.known = true

	for _, name := range read {
		if name != "" && !slices.Contains(g.held, name) {
			g.held = append(g.held, name)
			gained = true
		}
	}

	slices.Sort(g.held)

	return gained
}
