package nodeclient

import (
	"slices"
	"sync"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// workspaceCapability is what this process's registrations say it can do with workspaces:
// one value every registration reads, whichever path sends it, so a drain's and a
// recovery's say what the first did.
//
// IT ONLY GROWS (#1302). A node computes its capability when it starts, and one whose egress
// host became ready later (another node owned its network namespace's tables, or the role's
// guard was missing) runs workspaces from then on: a sweep that finds more registers again
// to say so. What it published stays published, as before this, since nothing says what
// the plane does with a node that stops advertising what its workspaces run on.
type workspaceCapability struct {
	mu        sync.Mutex
	published *nodeapi.WorkspaceCapability
}

func newWorkspaceCapability(initial *nodeapi.WorkspaceCapability) *workspaceCapability {
	return &workspaceCapability{published: cloneCapability(initial)}
}

// get is what a registration says now; nil for nothing.
func (w *workspaceCapability) get() *nodeapi.WorkspaceCapability {
	if w == nil {
		return nil
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	return cloneCapability(w.published)
}

// awaiting says whether something a node's host readiness gates, running workspaces or
// browser sessions, is not yet published: once both are, asking again gains nothing, and
// each asking can change the host's rules. NOT ITS OWN ADDRESS (#1509), which ownAddress reads
// on its own at every pass of the loop and every registration, cheaply and changing nothing.
func (w *workspaceCapability) awaiting() bool {
	if w == nil {
		return false
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	return w.published == nil || !w.published.Runs || !w.published.Browsers
}

// ownAddress takes what the node says of its own address now (#1509) into what is published,
// answering whether that changed it: from yes to could-not-tell as well as back, since an answer
// goes stale with the clock and the plane places by each registration's word. Nothing is published
// for a node that runs nothing a person drives, and a word of none is no news.
func (w *workspaceCapability) ownAddress(said string) bool {
	if w == nil || said == "" {
		return false
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.published == nil || w.published.OwnAddress == said {
		return false
	}

	w.published.OwnAddress = said

	return true
}

// gain takes into what is published whatever now adds to it, answering whether it added
// anything. A capability of another store is not this node's to merge, and adds nothing.
func (w *workspaceCapability) gain(now *nodeapi.WorkspaceCapability) bool {
	if w == nil || now == nil {
		return false
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.published == nil {
		w.published = cloneCapability(now)

		return true
	}

	if now.Store != w.published.Store {
		return false
	}

	merged := *cloneCapability(w.published)
	merged.Runs = merged.Runs || now.Runs
	merged.Builds = merged.Builds || now.Builds
	merged.Suspends = merged.Suspends || now.Suspends
	merged.Forks = merged.Forks || now.Forks
	merged.Browsers = merged.Browsers || now.Browsers

	// THE OWN ADDRESS IS WHAT THE NODE SAYS NOW (#1509), yes or could-not-tell either way, since its
	// answer goes stale with the clock; a reading that says nothing of it leaves what was published.
	if now.OwnAddress != "" {
		merged.OwnAddress = now.OwnAddress
	}

	// THE SIZE A CHECKOUT IS CREATED AT IS WHAT A READING THAT RUNS WORKSPACES SAYS (#516): a node
	// that became ready since it registered says it only now, beside Runs, which is what makes the
	// reading a gain; a reading that says none leaves what was published.
	if now.Runs && now.VolumeBytes > 0 {
		merged.VolumeBytes = now.VolumeBytes
	}

	for _, home := range now.Homes {
		if !merged.ServesHome(home.Kind) {
			merged.Homes = append(merged.Homes, home)
		}
	}

	// FORKING IS SAID APART ONLY BY A NODE THAT DOES NOT SUSPEND (NodeWorkspaceCapability):
	// one that suspends forks too, and says so by Suspends alone.
	if merged.Suspends {
		merged.Forks = false
	}

	gained := merged.Runs != w.published.Runs || merged.Builds != w.published.Builds ||
		merged.Suspends != w.published.Suspends || merged.Forks != w.published.Forks ||
		merged.Browsers != w.published.Browsers || len(merged.Homes) != len(w.published.Homes) ||
		merged.OwnAddress != w.published.OwnAddress

	w.published = &merged

	return gained
}

func cloneCapability(c *nodeapi.WorkspaceCapability) *nodeapi.WorkspaceCapability {
	if c == nil {
		return nil
	}

	out := *c
	out.Homes = slices.Clone(c.Homes)

	return &out
}
