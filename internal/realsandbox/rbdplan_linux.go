//go:build linux

package realsandbox

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// recordedCall is one call the wrapper recorded: its arguments, as read, and what
// became of it.
type recordedCall struct {
	name string
	call rbdCall
	// args are its arguments as the wrapper recorded them whole, nil where they were not,
	// kept only to name a call the plan cannot read.
	args []string
	// own says a test made it itself, through OwnRBD, and not billet's client.
	own bool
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

// unmapPlan is what a teardown undoes and what it only reports; refused says it undoes
// nothing, and why.
type unmapPlan struct {
	unmap   map[string]unmap
	report  []string
	refused string
}

// planUnmaps answers the images the runs made and mapped, each to be unmapped by its
// spec, reading calls in the order they began, which their names keep. It refuses
// wholesale rather than judge a case it cannot prove (#1451):
//
//   - a call not read whole may have made, mapped or removed anything, so with one
//     the plan is refused, though still made so what it names can be reported;
//   - an image is the runs' on a cluster (its --conf) once a create, clone, cp or
//     import of it ended with status 0, or a rename of an image so made ended so with no
//     call having taken the source's name away before it;
//   - every map of an image the runs made counts, on the cluster it was made on and
//     after it was made, whatever became of the map, less each unmap of it by spec that
//     ended well: what is counted bounds how often the kernel's table may be asked to
//     give it up (unmapWhatTheRunsMade);
//   - a spec any call asked to remove or rename away, in any order, on any cluster and
//     with any status, is never unmapped: what has its name may be another's by now;
//   - nor is a spec any call mapped on two clusters, made there or not, a spec an unmap
//     by spec with no status named, a snapshot's map, or a map of an image the runs did
//     not make, which a production party maps of its own;
//   - nor is a store's lock image (rbdLockImages) ever the runs', even one a run made: every
//     party on its pool shares it by name, so whichever run's create came first made it for
//     all of them.
//
// What a spec is counted bounds its unmaps, but an unmap by a device's path (every one
// the Ceph store makes) names no spec and is not subtracted, so after a clean run the
// count is every map: the bound holds the teardown to the runs' own maps only because
// the kernel's table names a device by pool and image, not cluster, and the images the
// runs made have names no other party gives on any cluster (a lease's, or a time's and
// a nonce's).
func planUnmaps(calls []recordedCall) unmapPlan {
	plan := unmapPlan{unmap: map[string]unmap{}}

	ordered := slices.Clone(calls)
	slices.SortStableFunc(ordered, func(a, b recordedCall) int { return strings.Compare(a.name, b.name) })

	var unread []string

	taken := map[string]bool{}
	// released counts each spec's unmaps by spec that ended well, on any cluster: each
	// may have released a map of the runs', and a map not counted is never unmapped.
	released := map[string]int{}
	unended := map[string]bool{}
	// clusters is every cluster any call mapped a spec on, whether the runs made it there
	// or not: an unmap by spec takes whichever device the kernel lists first.
	clusters := map[string]map[string]bool{}

	for i := range ordered {
		c := &ordered[i]

		switch {
		case !c.call.understood:
			unread = append(unread, describeUnread(*c))
		case c.call.removed != "":
			taken[c.call.removed] = true
		case c.call.unmapped != "":
			switch {
			case c.done && c.status == 0:
				released[c.call.unmapped]++
			case !c.done:
				// AN UNMAP WITH NO STATUS may have released a map or not, so how many of the
				// spec's maps the runs left cannot be told.
				unended[c.call.unmapped] = true
			}
		case c.call.mapped != "":
			if clusters[c.call.mapped] == nil {
				clusters[c.call.mapped] = map[string]bool{}
			}

			clusters[c.call.mapped][c.call.cluster()] = true
		}
	}

	// REFUSED, IT STILL PLANS, so what it would have unmapped can be named as left.
	if len(unread) > 0 {
		named := unread
		if len(named) > unreadCalls {
			named = append(slices.Clone(named[:unreadCalls]), fmt.Sprintf("and %d more", len(unread)-unreadCalls))
		}

		plan.refused = fmt.Sprintf("%d recorded calls are not read (%s), and any of them may have made, mapped "+
			"or removed any image", len(unread), strings.Join(named, ", "))
	}

	type image struct{ cluster, spec string }

	made := map[image]bool{}

	for i := range ordered {
		c := &ordered[i]
		ended := c.done && c.status == 0

		switch {
		case c.call.created != "" && ended && !lockImage(c.call.created):
			made[image{c.call.cluster(), c.call.created}] = true
		case c.call.removed != "":
			// A NAME TAKEN AWAY IS NO LONGER THE RUNS', whatever the call answered: what has it
			// after may be another's, and a rename of it gives that away.
			was := made[image{c.call.cluster(), c.call.removed}]

			// ON EVERY CLUSTER, as taken is: two spellings of one cluster's --conf name
			// one image.
			for m := range made {
				if m.spec == c.call.removed {
					delete(made, m)
				}
			}

			if c.call.renamed != "" && ended && was && !lockImage(c.call.renamed) {
				made[image{c.call.cluster(), c.call.renamed}] = true
			}
		case c.call.mapped == "":
		case strings.Contains(c.call.mapped, "@"):
			plan.report = append(plan.report, c.name+": a map of the snapshot "+c.call.mapped)
		case !made[image{c.call.cluster(), c.call.mapped}]:
			plan.report = append(plan.report, c.name+": a map of "+c.call.mapped+", which no call recorded before it "+
				"made on its cluster")
		default:
			u := plan.unmap[c.call.mapped]
			u.identity = c.call.identity
			u.maps++
			plan.unmap[c.call.mapped] = u
		}
	}

	for _, spec := range slices.Sorted(maps.Keys(plan.unmap)) {
		switch {
		case taken[spec]:
			plan.report = append(plan.report, spec+": mapped by a run, which also asked to remove it or rename it "+
				"away, so its name may be another's")
		case len(clusters[spec]) > 1:
			plan.report = append(plan.report, spec+": mapped by the runs on more than one cluster")
		case unended[spec]:
			plan.report = append(plan.report, spec+": unmapped by a run whose end was not recorded")
		case plan.unmap[spec].maps <= released[spec]:
			plan.report = append(plan.report, spec+": unmapped by the runs as often as they mapped it")
		default:
			u := plan.unmap[spec]
			u.maps -= released[spec]
			plan.unmap[spec] = u

			continue
		}

		delete(plan.unmap, spec)
	}

	return plan
}

// cluster keys the cluster the call reached. A PIN IS PART OF IT, so the same conf under
// two pins, or under one and none, is two: an image made under one never authorises an
// unmap under the other, and what that leaves mapped is reported.
func (c rbdCall) cluster() string { return c.conf + "\x00" + c.monitors }

// lockImage says a spec (pool/image) names one of the store's lock images.
func lockImage(spec string) bool {
	_, name, _ := strings.Cut(spec, "/")

	return slices.Contains(rbdLockImages, name)
}

// A refusal spells out at most unreadCalls of the calls it cannot read, and quotes at most
// unreadArgs of one's arguments, each cut to unreadArgLen bytes, so a call is one look from
// its cause and no record fills the log.
const (
	unreadCalls  = 8
	unreadArgs   = 24
	unreadArgLen = 96
)

// rbdSecretOptions are the options rbd takes a secret by, and rbdSecretMapOptions the
// kernel map options that carry one: no shape billet gives has either, and a refusal
// withholds their values all the same.
var (
	rbdSecretOptions    = []string{"--key", "--secret"}
	rbdSecretMapOptions = []string{"secret=", "key="}
)

// describeUnread names a call the plan cannot read by its record and, where they were
// recorded whole, its arguments as given (#1664): quoted, bounded, and with any secret's
// value withheld.
func describeUnread(c recordedCall) string {
	if c.args == nil {
		return c.name
	}

	return c.name + ": rbd " + describeArgs(c.args)
}

// describeArgs is a call's arguments as a message shows them: quoted, bounded, and with any
// secret's value withheld.
func describeArgs(args []string) string {
	shown := make([]string, 0, min(len(args), unreadArgs)+1)

	for i, a := range args {
		if i == unreadArgs {
			shown = append(shown, fmt.Sprintf("and %d more", len(args)-i))

			break
		}

		shown = append(shown, strconv.Quote(cutArg(withheld(args, i, a))))
	}

	return strings.Join(shown, " ")
}

// withheld is the argument a at i of args with any secret it carries withheld: the value
// after a secret's option or in its --option=value spelling, and a kernel map option's.
func withheld(args []string, i int, a string) string {
	if i > 0 && slices.Contains(rbdSecretOptions, args[i-1]) {
		return "<withheld>"
	}

	for _, o := range rbdSecretOptions {
		if strings.HasPrefix(a, o+"=") {
			return o + "=<withheld>"
		}
	}

	// A MAP OPTION'S VALUE in every spelling rbd takes: joined to its option (-oVALUE,
	// --options=VALUE, and any other a parser may take), whatever came before it, or after -o
	// or --options.
	prefix := ""

	switch {
	case strings.HasPrefix(a, "--options="):
		prefix, a = "--options=", strings.TrimPrefix(a, "--options=")
	case strings.HasPrefix(a, "-o") && a != "-o":
		prefix, a = "-o", strings.TrimPrefix(a, "-o")
	case i > 0 && (args[i-1] == "-o" || args[i-1] == "--options"):
	default:
		return a
	}

	// ANY ITEM NAMING A SECRET, wherever in it: withholding too much costs nothing.
	items := strings.Split(a, ",")
	for j, item := range items {
		for _, o := range rbdSecretMapOptions {
			if at := strings.Index(item, o); at >= 0 {
				items[j] = item[:at+len(o)] + "<withheld>"
			}
		}
	}

	return prefix + strings.Join(items, ",")
}

// cutArg is a at most unreadArgLen bytes, saying where it was cut.
func cutArg(a string) string {
	if len(a) <= unreadArgLen {
		return a
	}

	return a[:unreadArgLen] + "..."
}
