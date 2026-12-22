package nodeplane

import "github.com/billet-dev/billet/internal/nodeapi"

// Contact is the plane's word on a node, for a browser deployment's idle stop (#2256).
type Contact struct {
	// Epoch is the registration the plane holds the node at.
	Epoch int64
	// InContact says the plane heard from it within its own contact window, the one past which
	// it forgets a silent node: a node the plane keeps only because it has commands in flight, or
	// one still registering, is held and not in contact.
	InContact bool
	// RunsNothing says the node's present process supplied its whole provider inventory to the
	// plane and it named nothing: the plane's own view, which a ledger write that failed, or a
	// registration that replaced the inventory and failed after, leaves apart from the ledger's.
	RunsNothing bool
	// Alone says the plane holds this node and no other, and no other is registering: a second
	// node registering is not yet in the ledger the judge read beside this.
	Alone bool
	// Asked says the node's wire carries a question of its host's upgrade claim
	// (nodeapi.VersionClaimQuestion), without which AskClaim asks it none.
	Asked bool
	// ClaimStop is the idle stop that last asked this registration's process a question of its
	// host's upgrade claim (AskClaim), ClaimAnswered its newest question once a claim of none that
	// carries it was kept, "" until then, and ClaimRefused whether any answer to any question of
	// that stop said anything but none, which nothing after it takes back.
	ClaimStop     string
	ClaimAnswered string
	ClaimRefused  bool
}

// ContactOf answers the plane's word on name, read under one lock, false for a node it does not
// hold, and false while the plane's lock is held: the plane holds it across ledger work, and an
// idle stop that waited for it would hold its cordon with it, so a busy plane is could-not-tell,
// which keeps the host up. It decides nothing of the plane's own expiry.
func (p *Plane) ContactOf(name string) (Contact, bool) {
	if !p.mu.TryLock() {
		return Contact{}, false
	}
	defer p.mu.Unlock()

	n, ok := p.nodes[name]
	if !ok {
		return Contact{}, false
	}

	c := Contact{
		Epoch: n.ledgerEpoch, RunsNothing: n.inventoryKnown && len(n.inventory) == 0, Alone: len(p.nodes) == 1,
		Asked: n.wireVersion >= nodeapi.VersionClaimQuestion, ClaimStop: n.question.stop, ClaimRefused: n.question.refused,
	}

	if n.question.answered {
		c.ClaimAnswered = n.question.current
	}

	for other := range p.registering {
		if other != name {
			c.Alone = false
		}
	}

	if _, registering := p.registering[name]; !registering {
		c.InContact = !n.lastSeen.Before(p.now().Add(-p.staleAfter()))
	}

	return c, true
}
