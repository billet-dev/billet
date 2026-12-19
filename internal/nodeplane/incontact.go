package nodeplane

// InContact answers the registration epoch the plane holds name at, and whether the plane heard
// from it within its own contact window, the one past which it forgets a silent node (#2256): a
// node the plane keeps only because it has commands in flight, or one still registering, is
// held and not in contact. It decides nothing of the plane's own expiry.
func (p *Plane) InContact(name string) (int64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	n, ok := p.nodes[name]
	if !ok {
		return 0, false
	}

	if _, registering := p.registering[name]; registering {
		return n.ledgerEpoch, false
	}

	return n.ledgerEpoch, !n.lastSeen.Before(p.now().Add(-p.staleAfter()))
}
