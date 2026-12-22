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
	// mapped is what a device map named: an image, or a snapshot (pool/image@snap);
	// unmaps says the call is a device unmap, which nothing may interrupt, and unmapped
	// what an unmap by spec named.
	mapped, unmapped string
	unmaps           bool
	// removed is an image the call took away from its name (rm, trash mv, or the
	// source of a rename); renamed is a rename's target.
	removed, renamed string
	// conf is the configuration the call reached its cluster by (--conf, "" for
	// the default), so an image made on one cluster never authorises an unmap on
	// another; identity is the connection options, as given, for the unmap.
	conf     string
	identity []string
	// monitors are the monitors the call was pinned to (-m, "" for whatever conf names),
	// which decide its cluster over the configuration (#2369).
	monitors string
}

// cluster keys the cluster the call reached. A PIN IS PART OF IT, so the same conf under
// two pins, or under one and none, is two: an image made under one never authorises an
// unmap under the other, and what that leaves mapped is reported.
func (c rbdCall) cluster() string { return c.conf + "\x00" + c.monitors }

// rbdIdentityOptions take a value and say how to reach the cluster, each spelled one way
// only, as billet's store spells it (ceph.Client.identity); rbdValueOptions take a value
// and say nothing of it or of what a call makes, maps or removes; rbdSelectorOptions
// take a value that names an image in place of a spec, which billet gives only to a
// call that makes, maps and removes nothing, so one is read only beside such a verb.
// Nothing else that takes a value is read.
var (
	rbdIdentityOptions = map[string]bool{"-m": true, "--id": true, "--conf": true, "--keyring": true}
	rbdValueOptions    = map[string]bool{
		"--format": true, "-p": true, "--size": true, "--image-feature": true, "-o": true,
		"--rbd_blocklist_on_break_lock": true, "--object-size": true,
	}
	rbdSelectorOptions = map[string]bool{"--image-id": true, "--snap-id": true, "--from-snap": true, "--image": true}
)

// rbdFlags are the options billet's rbd calls give that take no value.
var rbdFlags = map[string]bool{"--read-only": true, "--all": true}

// rbdQuietVerbs are what billet's store and its real tests ask of rbd that makes no
// image, maps nothing and removes nothing; a verb not here, nor one that makes, maps or
// removes, is not read. `trash list`, `ls`, `rm` and `restore` are read with them: what
// a restore brings back is no image the runs made, so nothing maps it on their account.
var rbdQuietVerbs = map[string]bool{
	"info": true, "ls": true, "status": true, "snap": true, "image-meta": true, "lock": true, "flatten": true,
	"resize": true, "export": true, "diff": true, "children": true, "config": true,
}

// rbdName is one component of a spec as billet names one: never a separator, a space or
// anything a forged argument could hide a second field in.
var rbdName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// rbdLockImages are the store's lock images and its record of its trash claims' intents,
// the only names billet gives that begin with a dot (internal/store/ceph's LockImageName,
// GenerationLockName, cacheIndexName and claimIntentsImage, which the store's own test holds
// these to by reading its constants, so a change to the store fails in the store): read as an
// image's own name and nothing else, never a pool's or a snapshot's, so every run that takes
// a lock or records a claim is read whole (#1664, #1443).
var rbdLockImages = []string{".publish-lock", ".golden-generation-lock", ".cache-index", ".trash-claims", ".discards", ".captures"}

// LockImages are the names, each beginning with a dot, that a run's rbd calls read as the
// store's own images and never a run's.
func LockImages() []string { return slices.Clone(rbdLockImages) }

// parseRBDCall reads one call's arguments, as the wrapper recorded them.
func parseRBDCall(args []string) rbdCall {
	var (
		call  rbdCall
		words []string
		pool  string
		seen  = map[string]bool{}
		// selected says an option named an image in place of a spec.
		selected bool
	)

	for i := 0; i < len(args); i++ {
		a := args[i]

		switch {
		case a == "-":
			words = append(words, a)
		case rbdFlags[a]:
		case rbdIdentityOptions[a] || rbdValueOptions[a] || rbdSelectorOptions[a]:
			// EVERY VALUE OPTION ONCE, AND WITH A VALUE THAT IS ONE: never empty, never
			// another option, so nothing can be read as a value it is not.
			if seen[a] || i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "-") {
				return rbdCall{}
			}

			seen[a] = true
			selected = selected || rbdSelectorOptions[a]
			i++

			switch a {
			case "-p":
				pool = args[i]
			case "--conf":
				call.conf = args[i]
			case "-m":
				call.monitors = args[i]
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

		lockImage := !hasSnap && slices.Contains(rbdLockImages, parts[1])

		if !rbdName.MatchString(parts[0]) || (!rbdName.MatchString(parts[1]) && !lockImage) {
			return "", false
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

	quiet := verb == "device" && len(words) >= 2 && words[1] == "list" ||
		verb == "trash" && len(words) >= 2 && (words[1] == "list" || words[1] == "ls" || words[1] == "rm" ||
			words[1] == "restore") ||
		rbdQuietVerbs[verb]

	switch {
	case selected && !quiet:
		// AN OPTION THAT NAMES AN IMAGE, beside a call that makes, maps or removes one: rbd
		// may act on that image and not the spec read here.
		return rbdCall{}
	case verb == "create" && len(words) == 2:
		call.created, ok = spec(words[1], false)
	case (verb == "clone" || verb == "cp" || verb == "copy") && len(words) == 3 && pool == "":
		call.created, ok = spec(words[2], false)
	case verb == "import" && len(words) == 3 && pool == "":
		call.created, ok = spec(words[2], false)
	case verb == "device" && len(words) == 3 && words[1] == "map", verb == "map" && len(words) == 2:
		call.mapped, ok = spec(words[len(words)-1], true)
	case verb == "device" && len(words) == 3 && words[1] == "unmap", verb == "unmap" && len(words) == 2:
		// BY SPEC OR BY DEVICE, in either spelling, and nothing else: an unmap by spec names
		// what it released; one by a device's path, with no pool beside it, names nothing
		// the records can attribute. An unmap of any other shape, or beside an option that
		// names an image, is not read.
		call.unmaps = true

		if target := words[len(words)-1]; strings.HasPrefix(target, "/") {
			ok = pool == ""
		} else {
			call.unmapped, ok = spec(target, true)
		}
	case (verb == "rm" || verb == "remove") && len(words) == 2:
		call.removed, ok = spec(words[1], false)
	case verb == "trash" && len(words) == 3 && words[1] == "mv":
		call.removed, ok = spec(words[2], false)
	case verb == "rename" && len(words) == 3 && pool == "":
		if call.removed, ok = spec(words[1], false); ok {
			call.renamed, ok = spec(words[2], false)
		}
	case quiet:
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
