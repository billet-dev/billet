package app

import (
	"sync/atomic"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/nodeplane"
)

// planeMemoryReadings is where the allocator asks a guarded host's newest memory
// reading (#754): the node plane, once there is one. The allocator is built before
// the plane, which reads the allocator's lease TTL, so until the plane is installed
// every guarded host has no reading, which sells it nothing: could-not-tell.
type planeMemoryReadings struct {
	plane atomic.Pointer[nodeplane.Plane]
}

func (r *planeMemoryReadings) MemoryReading(node, incarnation string) (alloc.MemoryReading, bool) {
	p := r.plane.Load()
	if p == nil {
		return alloc.MemoryReading{}, false
	}

	return p.MemoryReading(node, incarnation)
}
