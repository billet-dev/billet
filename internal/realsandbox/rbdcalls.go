package realsandbox

import (
	"bytes"
	"regexp"
	"strings"
)

// rbdCall is one invocation of the sandbox's rbd, as its wrapper recorded it and as far
// as billet's own grammar of rbd reads it: the image it creates, the image or snapshot
// its map names, and the connection options it was given. A call this package does not
// read whole is not understood, and nothing it might have made or mapped is acted on.
type rbdCall struct {
	understood bool
	// created is the image a clone, create, cp or import made: pool/[namespace/]image.
	created string
	// mapped is what a device map named: an image, or a snapshot (image@snap).
	mapped string
	// identity is the connection options, as given, for the unmap of what it mapped.
	identity []string
}

// rbdValueOptions are the options billet's rbd calls give that take the next word as
// their value, and which of them say how to reach the cluster.
var rbdValueOptions = map[string]bool{
	"--id": true, "--conf": true, "-c": true, "--keyring": true, "-k": true,
	"--format": false, "-p": false, "--pool": false, "--namespace": false, "--size": false, "-s": false,
	"--image-feature": false, "-o": false, "--options": false, "--rbd_blocklist_on_break_lock": false,
}

// rbdFlags are the options billet's rbd calls give that take no value.
var rbdFlags = map[string]bool{"--read-only": true, "--exclusive": true, "--no-progress": true}

// rbdName is one component of a spec as billet names one: never a separator, a space or
// anything a forged argument could hide a second field in.
var rbdName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// parseRBDCall reads one call's arguments, as the wrapper recorded them.
func parseRBDCall(args []string) rbdCall {
	var (
		call            rbdCall
		words           []string
		pool, namespace string
	)

	for i := 0; i < len(args); i++ {
		a := args[i]

		switch {
		case a == "-":
			words = append(words, a)
		case strings.HasPrefix(a, "-"):
			if rbdFlags[a] {
				continue
			}

			identity, takes := rbdValueOptions[a]
			if !takes || i+1 >= len(args) {
				return rbdCall{}
			}

			i++

			switch a {
			case "-p", "--pool":
				pool = args[i]
			case "--namespace":
				namespace = args[i]
			}

			if identity {
				call.identity = append(call.identity, a, args[i])
			}
		default:
			words = append(words, a)
		}
	}

	spec := func(s string, snapshot bool) (string, bool) {
		image, snap, hasSnap := strings.Cut(s, "@")
		if hasSnap && (!snapshot || !rbdName.MatchString(snap)) {
			return "", false
		}

		parts := strings.Split(image, "/")

		switch {
		case len(parts) == 1 && pool != "":
			parts = []string{pool, parts[0]}
			if namespace != "" {
				parts = []string{pool, namespace, image}
			}
		case len(parts) == 1, len(parts) > 3:
			return "", false
		}

		for _, p := range parts {
			if !rbdName.MatchString(p) {
				return "", false
			}
		}

		out := strings.Join(parts, "/")
		if hasSnap {
			out += "@" + snap
		}

		return out, true
	}

	var ok bool

	switch {
	case len(words) == 2 && words[0] == "create":
		call.created, ok = spec(words[1], false)
	case len(words) == 3 && words[0] == "clone":
		call.created, ok = spec(words[2], false)
	case len(words) == 3 && (words[0] == "cp" || words[0] == "copy"):
		call.created, ok = spec(words[2], false)
	case len(words) == 3 && words[0] == "import":
		call.created, ok = spec(words[2], false)
	case len(words) == 3 && words[0] == "device" && words[1] == "map":
		call.mapped, ok = spec(words[2], true)
	case len(words) == 2 && words[0] == "map":
		call.mapped, ok = spec(words[1], true)
	case len(words) > 0 && (words[0] == "create" || words[0] == "clone" || words[0] == "cp" || words[0] == "copy" ||
		words[0] == "import" || words[0] == "map" || len(words) > 1 && words[0] == "device" && words[1] == "map"):
		// A SHAPE OF ONE THAT MAKES OR MAPS that billet does not give: not read.
		return rbdCall{}
	default:
		// Anything else makes no image and maps nothing.
		ok = true
	}

	if !ok {
		return rbdCall{}
	}

	call.understood = true

	return call
}

// splitIntent is a recorded intent's arguments: NUL-terminated, each, and nothing after
// the last. Anything else was written partly or by something else, and is not read.
func splitIntent(raw []byte) ([]string, bool) {
	if len(raw) == 0 || raw[len(raw)-1] != 0 {
		return nil, len(raw) == 0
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

// unmapPlan is what a teardown undoes, an image spec and the connection options of a
// map of it, and what it only reports.
type unmapPlan struct {
	unmap  map[string][]string
	report []string
}

// planUnmaps is the images a sandbox's runs made and mapped, each to be unmapped by its
// spec: an image made by a call recorded as ending with status 0, and named by any map
// recorded, ended or not, since a map killed before it answered may have mapped it. A
// snapshot's map, a map of an image the runs did not make, and a call not read whole are
// reported and never undone: a production party maps snapshots and images of its own
// (#1451).
func planUnmaps(calls []recordedCall) unmapPlan {
	plan := unmapPlan{unmap: map[string][]string{}}
	made := map[string]bool{}

	for _, c := range calls {
		if c.call.understood && c.call.created != "" && c.done && c.status == 0 {
			made[c.call.created] = true
		}
	}

	for _, c := range calls {
		switch {
		case !c.call.understood:
			plan.report = append(plan.report, c.name+": a call this teardown does not read, so whatever it mapped is left")
		case c.call.mapped == "":
		case strings.Contains(c.call.mapped, "@"):
			plan.report = append(plan.report, c.name+": a map of the snapshot "+c.call.mapped+", left as it is")
		case !made[c.call.mapped]:
			plan.report = append(plan.report, c.name+": a map of "+c.call.mapped+", which no call recorded here made, left as it is")
		default:
			if _, ok := plan.unmap[c.call.mapped]; !ok {
				plan.unmap[c.call.mapped] = c.call.identity
			}
		}
	}

	return plan
}
