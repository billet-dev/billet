package realsandbox

import (
	"regexp"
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

// rbdReadWords and cephReadWords are the commands, by their first words, that change nothing at
// their cluster: every one billet gives, and an unmap, which asks no monitor and whose
// kernel table is the host's (#2394). ANYTHING ELSE IS A CHANGE, so a command neither names
// is never let by unpinned.
var (
	rbdReadWords = [][]string{
		{"info"}, {"ls"}, {"status"}, {"children"}, {"diff"}, {"export"}, {"du"}, {"config", "pool", "list"}, {"device", "list"}, {"device", "unmap"},
		{"unmap"}, {"trash", "ls"}, {"trash", "list"}, {"snap", "ls"}, {"snap", "list"}, {"image-meta", "list"},
		{"image-meta", "get"}, {"lock", "ls"}, {"lock", "list"},
	}
	cephReadWords = [][]string{
		{"fsid"}, {"df"}, {"status"}, {"mon", "dump"}, {"osd", "dump"}, {"osd", "tree"}, {"osd", "metadata"},
		{"osd", "get-require-min-compat-client"}, {"osd", "pool", "ls"},
	}
)

// reads says words begin with one of commands.
func reads(commands [][]string, words []string) bool {
	return slices.ContainsFunc(commands, func(c []string) bool {
		return len(words) >= len(c) && slices.Equal(words[:len(c)], c)
	})
}

// monitorList is what a pin gives -m, as the store's pinFrom writes it: each monitor's
// addresses in brackets, a protocol, an address and a port. Nothing else is repeated in a
// message.
var monitorList = regexp.MustCompile(`^\[` + monitorAddr + `(,` + monitorAddr + `)*\](,\[` + monitorAddr +
	`(,` + monitorAddr + `)*\])*$`)

const monitorAddr = `v[12]:([0-9.]{7,15}|\[[0-9a-fA-F:.]{2,45}\]):[0-9]{1,5}`

// parseCephCall reads one ceph call as billet spells it: the options that say how to reach
// the cluster and the format, each once and with a value that is one, and its words. It
// answers the monitors, the words and whether the call was read; anything else is not.
func parseCephCall(args []string) (string, []string, bool) {
	var (
		monitors string
		words    []string
		seen     = map[string]bool{}
	)

	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case rbdIdentityOptions[a] || a == "--format":
			if seen[a] || i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "-") {
				return "", nil, false
			}

			seen[a] = true
			i++

			if a == "-m" {
				monitors = args[i]
			}
		case strings.HasPrefix(a, "-"):
			return "", nil, false
		default:
			words = append(words, a)
		}
	}

	return monitors, words, len(words) > 0
}

// judgePins judges billet's own calls: a test's, through OwnRBD, are left out. A call it
// cannot read is a failure, since what it reached cannot be told; one whose record was not
// read is its caller's to fail. `ceph mon dump` is not named among the unpinned, since a pin
// is what it answers.
func judgePins(calls []recordedCall, ceph [][]string) pinVerdict {
	var v pinVerdict

	judge := func(name, monitors string, understood, read bool, shown string) {
		switch {
		case monitors != "" && !monitorList.MatchString(monitors):
			v.failures = append(v.failures, name+": a call of billet's names monitors no pin writes, so its cluster "+
				"cannot be told")
		case !understood:
			v.failures = append(v.failures, "which cluster a call of billet's reached cannot be read: "+shown)
		case monitors != "":
			v.pinned++

			if !slices.Contains(v.monitors, monitors) {
				v.monitors = append(v.monitors, monitors)
			}
		case !read:
			v.failures = append(v.failures, "a call of billet's changes something and names no monitors, so its "+
				"cluster is whatever its configuration then says: "+shown)
		default:
			v.unpinned = append(v.unpinned, shown)
		}
	}

	for i := range calls {
		if c := &calls[i]; !c.own && c.args != nil {
			judge(c.name, c.call.monitors, c.call.understood, reads(rbdReadWords, c.call.words), describeUnread(*c))
		}
	}

	for _, args := range ceph {
		monitors, words, ok := parseCephCall(args)
		if ok && monitors == "" && slices.Equal(words, []string{"mon", "dump"}) {
			continue
		}

		judge("a ceph call", monitors, ok, reads(cephReadWords, words), "ceph "+describeArgs(args))
	}

	if len(v.monitors) > 1 {
		v.failures = append(v.failures, "billet's calls named more than one set of monitors: "+
			strings.Join(v.monitors, " and "))
	}

	return v
}
