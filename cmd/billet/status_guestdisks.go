package main

import (
	"context"
	"fmt"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

// printGuestDisks says which Firecracker hosts take no untrusted work for their guest-disks
// rules, and which are not judged (#1761).
func printGuestDisks(ctx context.Context, env cli.Env, a *alloc.Allocator) {
	hosts, err := a.GuestDisksHosts(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "disks     unavailable: %v\n", err)

		return
	}

	for _, line := range guestDisksLines(hosts) {
		fmt.Fprintln(env.Stdout, line)
	}
}

// guestDisksLines renders the hosts placement refuses untrusted work or does not judge for
// their guest-disks rules: nothing when there are none.
func guestDisksLines(hosts []alloc.GuestDisksHost) []string {
	var refused, unjudged []alloc.GuestDisksHost
	for _, h := range hosts {
		if h.Judged {
			refused = append(refused, h)
		} else {
			unjudged = append(unjudged, h)
		}
	}

	var lines []string
	if len(refused) > 0 {
		lines = append(lines, fmt.Sprintf("disks     %d host(s) placed no untrusted work: their udev may read "+
			"what a guest writes to its disks", len(refused)))
		for _, h := range refused {
			lines = append(lines, fmt.Sprintf("          %-24s %s", h.Node, guestDisksWhy(h.Said)))
		}
	}

	if len(unjudged) > 0 {
		lines = append(lines, fmt.Sprintf("disks     %d host(s) not judged: their node is below wire %d, which "+
			"says the rules, so they take untrusted work as before until it is upgraded", len(unjudged),
			alloc.GuestDisksWireVersion))
		for _, h := range unjudged {
			lines = append(lines, "          "+h.Node)
		}
	}

	return lines
}

// guestDisksWhy is what a judged host's state says, and what to do about it.
func guestDisksWhy(said config.GuestDisks) string {
	switch said {
	case config.GuestDisksDiffers:
		return "its guest-disks rules are not this billet's; converge the host (a rollout alone does not " +
			"install them), and `billet check` there names the differences"
	case config.GuestDisksAbsent:
		return "its guest-disks rules are installed nowhere udev reads; converge the host or install the package"
	case config.GuestDisksUnread:
		return "its node could not read its guest-disks rules; `billet check` there says why"
	default:
		return "its node has not said what it found of its guest-disks rules yet"
	}
}
