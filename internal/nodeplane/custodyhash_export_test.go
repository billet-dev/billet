package nodeplane

import "crypto/sha256"

// CustodyHashForTest is the custody hash the plane recorded for an incarnation's registration.
func (p *Plane) CustodyHashForTest(incarnation string) ([sha256.Size]byte, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	h, ok := p.custodyHashes[incarnation]

	return h, ok
}
