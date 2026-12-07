package nodeclient

import (
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
)

// WHAT A NODE PUBLISHES OF WORKSPACES ONLY GROWS (#1302): a reading that adds to it is
// taken and answers that it grew; one that adds nothing, says less, or names another store
// changes nothing.
func TestAPublishedWorkspaceCapabilityOnlyGrows(t *testing.T) {
	t.Parallel()

	w := newWorkspaceCapability(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Builds: true})

	if w.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Builds: true}) {
		t.Fatal("a reading that adds nothing was taken as a gain")
	}

	if !w.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true, Browsers: true,
		Homes: []nodeapi.HomeBackend{{Kind: "cephfs"}}}) {
		t.Fatal("a reading that can now run workspaces was not taken as a gain")
	}

	got := w.get()
	if !got.Runs || !got.Builds || !got.Browsers || !got.ServesHome("cephfs") {
		t.Fatalf("the published capability = %+v, want what it had and what it gained", got)
	}

	for name, reading := range map[string]*nodeapi.WorkspaceCapability{
		"less":          {Store: "ceph:s/p"},
		"nothing":       nil,
		"another store": {Store: "ceph:t/p", Suspends: true, Forks: true},
	} {
		if w.gain(reading) {
			t.Errorf("a reading of %s was taken as a gain", name)
		}
	}

	if got := w.get(); !got.Runs || !got.Browsers || got.Suspends {
		t.Fatalf("the published capability after readings that add nothing = %+v", got)
	}

	// A NODE THAT PUBLISHED NOTHING PUBLISHES WHAT IT CAN DO ONCE IT CAN.
	empty := newWorkspaceCapability(nil)
	if empty.get() != nil || !empty.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true}) ||
		!empty.get().Runs {
		t.Fatalf("a node that published nothing = %+v", empty.get())
	}

	// AND WHAT A CALLER IS HANDED IS ITS OWN.
	handed := w.get()
	handed.Runs = false

	if !w.get().Runs {
		t.Fatal("a caller changed the published capability through what it was handed")
	}
}

// EACH THING A NODE CAN COME TO DO IS A GAIN ON ITS OWN (#1302), and a node awaits its host's
// readiness until running workspaces and browser sessions are both published.
func TestEachWorkspaceCapabilityIsAGainOnItsOwn(t *testing.T) {
	t.Parallel()

	for name, now := range map[string]*nodeapi.WorkspaceCapability{
		"runs":     {Store: "ceph:s/p", Runs: true},
		"builds":   {Store: "ceph:s/p", Builds: true},
		"suspends": {Store: "ceph:s/p", Suspends: true},
		"forks":    {Store: "ceph:s/p", Forks: true},
		"browsers": {Store: "ceph:s/p", Browsers: true},
		"a home":   {Store: "ceph:s/p", Homes: []nodeapi.HomeBackend{{Kind: "cephfs"}}},
	} {
		w := newWorkspaceCapability(&nodeapi.WorkspaceCapability{Store: "ceph:s/p"})
		if !w.gain(now) {
			t.Errorf("a reading that adds %s was not taken as a gain", name)
		}
	}

	// ONE THAT SUSPENDS FORKS TOO, and says so by Suspends alone.
	w := newWorkspaceCapability(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Forks: true})
	w.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Suspends: true})

	if got := w.get(); !got.Suspends || got.Forks {
		t.Errorf("a node that came to suspend = %+v, want Suspends alone", got)
	}

	for name, c := range map[string]struct {
		published *nodeapi.WorkspaceCapability
		awaiting  bool
	}{
		"nothing":       {nil, true},
		"runs alone":    {&nodeapi.WorkspaceCapability{Runs: true}, true},
		"browsers only": {&nodeapi.WorkspaceCapability{Browsers: true}, true},
		"both":          {&nodeapi.WorkspaceCapability{Runs: true, Browsers: true, Suspends: true}, false},
		// A NODE THAT RUNS WORKSPACES AND DOES NOT SAY IT SUSPENDS ASKS AGAIN (#514): its gate may not
		// have been able to tell.
		"both, not suspending": {&nodeapi.WorkspaceCapability{Runs: true, Browsers: true}, true},
		// ITS OWN ADDRESS IS READ ON ITS OWN AFTER EACH SWEEP (#1509), never by asking the whole capability.
		"both, its own address unlearned": {&nodeapi.WorkspaceCapability{Runs: true, Browsers: true,
			Suspends: true, OwnAddress: nodeapi.OwnAddressUnlearned}, false},
		"both, its own address refused": {&nodeapi.WorkspaceCapability{Runs: true, Browsers: true,
			Suspends: true, OwnAddress: nodeapi.OwnAddressRefused}, false},
	} {
		if got := newWorkspaceCapability(c.published).awaiting(); got != c.awaiting {
			t.Errorf("a node that published %s awaits %t, want %t", name, got, c.awaiting)
		}
	}
}

// WHAT A NODE SAYS OF ITS OWN ADDRESS IS WHAT IT SAYS NOW (#1437, #1509): learning one is a change, and so is
// falling back to could-not-tell once its answer goes stale, each registered again; a reading that says
// nothing of it leaves what was published, and ownAddress, the cheap read after each sweep, does the same
// without asking anything else. Awaiting asks the full capability again only for what readiness gates.
func TestWhatANodeSaysOfItsOwnAddressFollowsWhatItSaysNow(t *testing.T) {
	t.Parallel()

	w := newWorkspaceCapability(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true, Browsers: true,
		Suspends: true, OwnAddress: nodeapi.OwnAddressUnlearned})

	if w.awaiting() {
		t.Fatal("a node that published what it runs awaits its full capability for its own address alone")
	}

	if w.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true, OwnAddress: nodeapi.OwnAddressUnlearned}) {
		t.Fatal("a reading that still says could-not-tell was taken as a change")
	}

	if !w.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true, OwnAddress: nodeapi.OwnAddressRefused}) ||
		w.get().OwnAddress != nodeapi.OwnAddressRefused {
		t.Fatalf("a reading that learned its own address was not taken: %+v", w.get())
	}

	if w.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true}) ||
		w.get().OwnAddress != nodeapi.OwnAddressRefused {
		t.Fatalf("a reading saying nothing of it changed what was published: %+v", w.get())
	}

	// STALE: the fall is a change, registered again.
	if !w.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true, OwnAddress: nodeapi.OwnAddressUnlearned}) ||
		w.get().OwnAddress != nodeapi.OwnAddressUnlearned {
		t.Fatalf("a reading that can no longer vouch was not taken: %+v", w.get())
	}

	// THE CHEAP READ, both ways, and no news for the same word or none.
	for _, c := range []struct {
		said    string
		changed bool
		want    string
	}{
		{nodeapi.OwnAddressRefused, true, nodeapi.OwnAddressRefused},
		{nodeapi.OwnAddressRefused, false, nodeapi.OwnAddressRefused},
		{"", false, nodeapi.OwnAddressRefused},
		{nodeapi.OwnAddressUnlearned, true, nodeapi.OwnAddressUnlearned},
	} {
		if got := w.ownAddress(c.said); got != c.changed || w.get().OwnAddress != c.want {
			t.Fatalf("ownAddress(%q) = %t, published %q; want %t, %q", c.said, got, w.get().OwnAddress, c.changed,
				c.want)
		}
	}

	// NOTHING PUBLISHED, NOTHING TO CHANGE: a node that runs nothing a person drives says nothing of it.
	if newWorkspaceCapability(nil).ownAddress(nodeapi.OwnAddressRefused) {
		t.Fatal("a node that published nothing published an own address")
	}
}

// EVERY REGISTRATION SAYS WHAT THE NODE SAYS OF ITS OWN ADDRESS NOW (#1509), a retry's and a reconnect's
// among them: a word published before it went stale is never sent again as yes.
func TestEveryRegistrationSaysTheOwnAddressAsItIsNow(t *testing.T) {
	t.Parallel()

	said := nodeapi.OwnAddressUnlearned
	o := LoopOptions{
		OwnAddressNow: func() string { return said },
		workspaces: newWorkspaceCapability(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true,
			OwnAddress: nodeapi.OwnAddressRefused}),
	}

	if got := o.registration().Workspaces; got == nil || got.OwnAddress != nodeapi.OwnAddressUnlearned || !got.Runs {
		t.Fatalf("a registration after the word fell said %+v, want could-not-tell and what it runs", got)
	}

	said = nodeapi.OwnAddressRefused
	if got := o.registration().Workspaces; got == nil || got.OwnAddress != nodeapi.OwnAddressRefused {
		t.Fatalf("a registration after the word rose said %+v, want yes", got)
	}
}
