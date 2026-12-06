//go:build linux

package realsandbox

import (
	"slices"
	"strings"
)

// recordedCall is one call the wrapper recorded: its arguments, as read, and what
// became of it.
type recordedCall struct {
	name string
	call rbdCall
	// pid and start are the rbd's own, recorded before it ran; ran says they were.
	pid   int
	start uint64
	ran   bool
	// done says the wrapper saw it end, with status.
	done   bool
	status int
}

// unmap is one image a teardown unmaps by its spec: as many times as the runs mapped
// it at most, with the identity of its last map.
type unmap struct {
	identity []string
	maps     int
}

// unmapPlan is what a teardown undoes and what it only reports.
type unmapPlan struct {
	unmap  map[string]unmap
	report []string
}

// planUnmaps reads calls in the order they were made, which their names keep, and
// answers the images the runs made and mapped, each to be unmapped by its spec. An
// image is made by a call that ended with status 0 and unmade by a later rm, trash mv
// or rename of it; a map counts if it may have mapped (still running when it was
// recorded, or ended with status 0) on the cluster its image was made on, while its
// image was made. An image unmade after its map, a snapshot's map, a map of an image
// the runs did not make, and a call not read whole are reported and never undone: a
// production party maps snapshots and images of its own (#1451).
func planUnmaps(calls []recordedCall) unmapPlan {
	plan := unmapPlan{unmap: map[string]unmap{}}

	type made struct {
		conf   string
		mapped bool
	}

	images := map[string]made{}
	gone := map[string]bool{}

	ordered := slices.Clone(calls)
	slices.SortFunc(ordered, func(a, b recordedCall) int { return strings.Compare(a.name, b.name) })

	for i := range ordered {
		c := &ordered[i]
		ended := c.done && c.status == 0

		switch {
		case !c.call.understood:
			plan.report = append(plan.report, c.name+": a call this teardown does not read, so whatever it mapped is left")

			continue
		case c.call.created != "" && ended:
			images[c.call.created] = made{conf: c.call.conf}
			delete(gone, c.call.created)
		case c.call.removed != "" && (ended || !c.done):
			// A REMOVAL THAT MAY HAVE HAPPENED takes the image from the runs: whatever has
			// its name after it is not theirs to unmap.
			if m, ok := images[c.call.removed]; ok {
				delete(images, c.call.removed)

				if m.mapped {
					gone[c.call.removed] = true
				}

				if c.call.renamed != "" && ended {
					images[c.call.renamed] = made{conf: m.conf}
				}
			}
		case c.call.mapped == "" || (c.done && c.status != 0):
		case strings.Contains(c.call.mapped, "@"):
			plan.report = append(plan.report, c.name+": a map of the snapshot "+c.call.mapped+", left as it is")
		default:
			m, ok := images[c.call.mapped]
			if !ok || m.conf != c.call.conf {
				plan.report = append(plan.report, c.name+": a map of "+c.call.mapped+", which no call recorded here made on "+
					"its cluster, left as it is")

				continue
			}

			m.mapped = true
			images[c.call.mapped] = m
			u := plan.unmap[c.call.mapped]
			u.maps++
			u.identity = c.call.identity
			plan.unmap[c.call.mapped] = u
		}
	}

	for spec := range plan.unmap {
		if gone[spec] && images[spec] == (made{}) {
			plan.report = append(plan.report, spec+": mapped by a run and then taken from its name, so a map of it is "+
				"left as it is")

			delete(plan.unmap, spec)
		}
	}

	return plan
}
