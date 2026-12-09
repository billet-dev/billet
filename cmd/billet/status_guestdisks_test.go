package main

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
)

// STATUS NAMES EACH HOST REFUSED UNTRUSTED WORK FOR ITS GUEST-DISKS RULES, WITH WHAT TO DO, AND EACH
// NOT JUDGED (#1761): a host whose rules differ is told to converge, since a rollout alone does not
// install them; one below the wire is said to take untrusted work as before; and nothing is said
// when no host is either.
func TestStatusNamesHostsRefusedOrNotJudgedForTheirGuestDisks(t *testing.T) {
	t.Parallel()

	if lines := guestDisksLines(nil); len(lines) != 0 {
		t.Fatalf("no host gave lines %q", lines)
	}

	lines := guestDisksLines([]alloc.GuestDisksHost{
		{Node: "fc1", Judged: true, Said: config.GuestDisksDiffers},
		{Node: "fc2", Judged: true, Said: config.GuestDisksAbsent},
		{Node: "fc3", Judged: true, Said: config.GuestDisksUnread},
		{Node: "fc4", Judged: true},
		{Node: "old1"},
	})
	text := strings.Join(lines, "\n")

	for _, want := range []string{
		"disks     4 host(s) placed no untrusted work",
		"fc1", "not this billet's; converge the host (a rollout alone does not install them)",
		"fc2", "installed nowhere udev reads",
		"fc3", "could not read its guest-disks rules",
		"fc4", "has not said what it found",
		"disks     1 host(s) not judged: their node is below wire 106",
		"take untrusted work as before",
		"          old1",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("status says\n%s\nwithout %q", text, want)
		}
	}

	if strings.Index(text, "old1") < strings.Index(text, "not judged") {
		t.Errorf("the host not judged is listed under the refused ones:\n%s", text)
	}
}
