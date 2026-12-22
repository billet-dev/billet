package realsandbox

import (
	"slices"
	"strings"
)

// pinVerdict is whether what billet's client asked of Ceph in a sandbox's runs was all of
// one cluster (#2397).
type pinVerdict struct {
	// monitors are the sets of monitors the calls named, and pinned how many named one.
	monitors []string
	pinned   int
	// failures are what the runs are failed for: more than one set of monitors, or a call
	// that changes something and names none, so it changed whatever its configuration then
	// named; unpinned are the reads and unmaps that named none, for a person to read.
	failures, unpinned []string
}

// changingWords are the words by which an rbd or a ceph call changes something at its
// cluster, or attaches the host to it. An unmap is not one: the kernel's table is the
// host's, and it asks no monitor (#2394).
var changingWords = []string{
	"add", "clone", "cp", "create", "flatten", "import", "map", "mv", "protect", "purge", "remove", "rename",
	"resize", "restore", "rm", "set", "unprotect",
}

// judgePins judges billet's own calls: a test's, through OwnRBD, are left out, and a call
// not read whole is the plan's to refuse. `ceph mon dump` names none by its nature, since a
// pin is what it answers.
func judgePins(calls []recordedCall, ceph [][]string) pinVerdict {
	var v pinVerdict

	judge := func(args []string, shown string) {
		if mons := monitorsOf(args); mons != "" {
			v.pinned++

			if !slices.Contains(v.monitors, mons) {
				v.monitors = append(v.monitors, mons)
			}

			return
		}

		if slices.ContainsFunc(args, func(a string) bool { return slices.Contains(changingWords, a) }) {
			v.failures = append(v.failures, "a call of billet's changes something and names no monitors, so its "+
				"cluster is whatever its configuration then says: "+shown)

			return
		}

		v.unpinned = append(v.unpinned, shown)
	}

	for i := range calls {
		if c := &calls[i]; !c.own && c.args != nil {
			judge(c.args, describeUnread(*c))
		}
	}

	for _, args := range ceph {
		if monitorsOf(args) == "" && slices.Contains(args, "mon") && slices.Contains(args, "dump") {
			continue
		}

		shown := describeUnread(recordedCall{name: "ceph", args: args})
		judge(args, strings.Replace(shown, "ceph: rbd ", "ceph ", 1))
	}

	if len(v.monitors) > 1 {
		v.failures = append(v.failures, "billet's calls named more than one set of monitors: "+
			strings.Join(v.monitors, " and "))
	}

	return v
}

// monitorsOf is what args names after -m, "" for nothing.
func monitorsOf(args []string) string {
	at := slices.Index(args, "-m")
	if at < 0 || at+1 >= len(args) {
		return ""
	}

	return args[at+1]
}
