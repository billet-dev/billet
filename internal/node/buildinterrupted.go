package node

import (
	"time"

	"github.com/junioryono/billet/internal/lease"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
)

// interruption is a workspace compute's instance its provider asked to stop, and when it last did.
type interruption struct {
	unfit string
	seen  time.Time
}

// interruptedForget is how long an interruption is kept after its notices stop: its provider
// names it again every poolStopRepeat while the guest is listed, so one unseen this long is gone.
const interruptedForget = 10 * time.Minute

// nodeUnfitReasons maps the reasons a provider stops a guest for to what golden_held answers a
// golden build interrupted for them (#1487). A root pool's is none: a build's root is never on it.
var nodeUnfitReasons = map[string]string{
	lease.EgressUnrestoredReason: nodeapi.UnfitEgressUnrestored,
}

// recordInterruption records that instance, named as a compute's is, was interrupted for unfit, and
// reports whether it was recorded; an instance named for anything else is not. Said once an
// instance, as its provider names it again every poolStopRepeat.
func (r *Runner) recordInterruption(instance, unfit string) bool {
	compute, ok := provider.LeaseOf(instance)
	if !ok || workspace.CheckID(compute) != nil {
		return false
	}

	now := r.now()

	r.mu.Lock()
	if r.interrupted == nil {
		r.interrupted = map[string]interruption{}
	}

	for name, i := range r.interrupted {
		if now.Sub(i.seen) > interruptedForget {
			delete(r.interrupted, name)
		}
	}

	_, known := r.interrupted[instance]
	r.interrupted[instance] = interruption{unfit: unfit, seen: now}
	r.mu.Unlock()

	if !known {
		r.log.Warn("an instance no lease or custody entry holds was closed by its node; a golden build's next "+
			"poll is answered unfit for it", "instance", instance, "reason", unfit)
	}

	return true
}

// interruptedFor is what instance was interrupted for, or "" for nothing, or for a record whose
// notices stopped interruptedForget ago.
func (r *Runner) interruptedFor(instance string) string {
	now := r.now()

	r.mu.Lock()
	defer r.mu.Unlock()

	i, ok := r.interrupted[instance]
	if !ok || now.Sub(i.seen) > interruptedForget {
		return ""
	}

	return i.unfit
}
