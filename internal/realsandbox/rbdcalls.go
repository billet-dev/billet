package realsandbox

import (
	"bytes"
	"regexp"
	"slices"
	"strings"
)

// rbdCall is one invocation of the sandbox's rbd, as its wrapper recorded it and as far
// as billet's own grammar of rbd reads it. A call this package does not read whole is
// not understood, and nothing it might have made or mapped is acted on: every shape
// billet's store does not give (a namespace, a pool given twice, an unknown verb or
// option) is one.
type rbdCall struct {
	understood bool
	// created is the image a clone, create, cp or import made: pool/image.
	created string
	// mapped is what a device map named: an image, or a snapshot (pool/image@snap).
	mapped string
	// removed is an image the call took away from its name (rm, trash mv, or the
	// source of a rename); renamed is a rename's target.
	removed, renamed string
	// conf is the configuration the call reached its cluster by (--conf or -c, "" for
	// the default), so an image made on one cluster never authorises an unmap on
	// another; identity is the connection options, as given, for the unmap.
	conf     string
	identity []string
}

// rbdIdentityOptions take a value and say how to reach the cluster; rbdValueOptions take
// a value and say nothing of it. Nothing else that takes a value is read.
var (
	rbdIdentityOptions = map[string]bool{"--id": true, "--conf": true, "-c": true, "--keyring": true, "-k": true}
	rbdValueOptions    = map[string]bool{
		"--format": true, "-p": true, "--pool": true, "--size": true, "-s": true, "--image-feature": true,
		"-o": true, "--options": true, "--rbd_blocklist_on_break_lock": true,
	}
)

// rbdFlags are the options billet's rbd calls give that take no value.
var rbdFlags = map[string]bool{"--read-only": true, "--exclusive": true, "--no-progress": true}

// rbdQuietVerbs are what billet's store asks of rbd that makes no image and maps
// nothing; a verb not here, nor one that makes, maps or removes, is not read.
var rbdQuietVerbs = map[string]bool{
	"info": true, "ls": true, "list": true, "du": true, "status": true, "snap": true, "image-meta": true,
	"lock": true, "feature": true, "flatten": true, "resize": true, "export": true, "diff": true,
	"children": true, "watch": true,
}

// rbdName is one component of a spec as billet names one: never a separator, a space or
// anything a forged argument could hide a second field in.
var rbdName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// parseRBDCall reads one call's arguments, as the wrapper recorded them.
func parseRBDCall(args []string) rbdCall {
	var (
		call  rbdCall
		words []string
		pool  string
		seen  = map[string]bool{}
	)

	for i := 0; i < len(args); i++ {
		a := args[i]

		switch {
		case a == "-":
			words = append(words, a)
		case rbdFlags[a]:
		case rbdIdentityOptions[a] || rbdValueOptions[a]:
			// EVERY VALUE OPTION ONCE, AND WITH A VALUE THAT IS ONE: never empty, never
			// another option, so nothing can be read as a value it is not.
			if seen[a] || i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "-") {
				return rbdCall{}
			}

			seen[a] = true
			i++

			switch a {
			case "-p", "--pool":
				if pool != "" {
					return rbdCall{}
				}

				pool = args[i]
			case "--conf", "-c":
				if call.conf != "" {
					return rbdCall{}
				}

				call.conf = args[i]
			case "--rbd_blocklist_on_break_lock":
				if args[i] != "true" && args[i] != "false" {
					return rbdCall{}
				}
			}

			if rbdIdentityOptions[a] {
				call.identity = append(call.identity, a, args[i])
			}
		case strings.HasPrefix(a, "-"):
			return rbdCall{}
		default:
			words = append(words, a)
		}
	}

	// spec is an image (or, where snapshot, a snapshot) as billet names one: pool/image,
	// the pool from -p only where the spec names none.
	spec := func(s string, snapshot bool) (string, bool) {
		image, snap, hasSnap := strings.Cut(s, "@")
		if hasSnap && (!snapshot || !rbdName.MatchString(snap)) {
			return "", false
		}

		parts := strings.Split(image, "/")

		switch {
		case len(parts) == 1 && pool != "":
			parts = []string{pool, parts[0]}
		case len(parts) != 2 || pool != "":
			// A NAMESPACE, NO POOL, OR A POOL GIVEN TWICE: shapes billet never gives,
			// whose image rbd may name otherwise than read here.
			return "", false
		}

		for _, p := range parts {
			if !rbdName.MatchString(p) {
				return "", false
			}
		}

		out := parts[0] + "/" + parts[1]
		if hasSnap {
			out += "@" + snap
		}

		return out, true
	}

	ok := true
	verb := ""

	if len(words) > 0 {
		verb = words[0]
	}

	switch {
	case verb == "create" && len(words) == 2:
		call.created, ok = spec(words[1], false)
	case (verb == "clone" || verb == "cp" || verb == "copy") && len(words) == 3 && pool == "":
		call.created, ok = spec(words[2], false)
	case verb == "import" && len(words) == 3 && pool == "":
		call.created, ok = spec(words[2], false)
	case verb == "device" && len(words) == 3 && words[1] == "map", verb == "map" && len(words) == 2:
		call.mapped, ok = spec(words[len(words)-1], true)
	case verb == "device" && len(words) >= 2 && (words[1] == "list" || words[1] == "ls" || words[1] == "unmap"):
	case (verb == "rm" || verb == "remove") && len(words) == 2:
		call.removed, ok = spec(words[1], false)
	case verb == "trash" && len(words) == 3 && words[1] == "mv":
		call.removed, ok = spec(words[2], false)
	case verb == "trash" && len(words) >= 2 && (words[1] == "ls" || words[1] == "list" || words[1] == "purge" ||
		words[1] == "rm" || words[1] == "remove"):
	case verb == "rename" && len(words) == 3 && pool == "":
		if call.removed, ok = spec(words[1], false); ok {
			call.renamed, ok = spec(words[2], false)
		}
	case rbdQuietVerbs[verb]:
	default:
		return rbdCall{}
	}

	if !ok {
		return rbdCall{}
	}

	call.understood = true

	return call
}

// splitIntent is a recorded intent's arguments: at least one, each NUL-terminated, and
// nothing after the last. Anything else, an empty file among it, was written partly or
// by something else, and is not read.
func splitIntent(raw []byte) ([]string, bool) {
	if len(raw) == 0 || raw[len(raw)-1] != 0 {
		return nil, false
	}

	var args []string

	for _, a := range bytes.Split(raw[:len(raw)-1], []byte{0}) {
		args = append(args, string(a))
	}

	return args, true
}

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
