package node

import (
	"errors"
	"sync"

	"github.com/billet-dev/billet/internal/provider"
)

// failedBuilds are the golden builds whose launch this process's backend read as failed (#2402), each by its
// compute with why. A build asked again once what its launch kept is gone is answered by that failure, never
// launched again: a store that fails each launch and its discard, and then lets the discard through, would
// otherwise have its build launched for ever, where one whose discard worked at once failed its golden the first
// time. In memory only, since a golden's build is never handed to another node process.
type failedBuilds struct {
	mu  sync.Mutex
	why map[string]error
	// order is the computes in the order they were added, the oldest first.
	order []string
}

// maxFailedBuilds bounds the builds remembered, the oldest forgotten first: forgetting one costs a launch.
const maxFailedBuilds = 1024

// note remembers compute's launch failed where err says its backend read it as failed; anything else is
// could-not-tell and is never held against the build.
func (f *failedBuilds) note(compute string, err error) {
	failed, ok := errors.AsType[*provider.BuildLaunchFailed](err)
	if !ok {
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.why == nil {
		f.why = map[string]error{}
	}

	if _, ok := f.why[compute]; ok {
		return
	}

	if len(f.order) >= maxFailedBuilds {
		delete(f.why, f.order[0])
		f.order = f.order[1:]
	}

	f.why[compute] = failed
	f.order = append(f.order, compute)
}

// of is why compute's launch failed, nil for none remembered.
func (f *failedBuilds) of(compute string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.why[compute]
}
