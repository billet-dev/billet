package nodeplane

import "crypto/sha256"

// CustodyHashForTest is the custody hash the plane recorded for a node process's registration.
func (p *Plane) CustodyHashForTest(node, incarnation string) ([sha256.Size]byte, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	h, ok := p.custodyHashes[[2]string{node, incarnation}]

	return h, ok
}
