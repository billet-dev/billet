//go:build linux

package guestmicrovm

import (
	"strings"
	"testing"
)

// THE MOUNT /PROC RESOLVES TO IS JUDGED, by its id: procfs at /proc with no option that hides a
// process is read; one that hides (hidepid, subset), another file system, or an id mountinfo
// does not list at /proc is refused, wherever in the list it is.
func TestOnlyAProcThatHidesNothingIsRead(t *testing.T) {
	t.Parallel()

	const (
		root   = "21 1 0:20 / / rw,relatime - overlay overlay rw\n"
		proc   = "22 21 0:21 / /proc rw,nosuid,nodev,noexec,relatime - proc proc rw\n"
		hiding = "40 21 0:40 / /proc rw,relatime - proc proc rw,hidepid=2\n"
	)

	for name, tc := range map[string]struct {
		mountinfo string
		id        uint64
	}{
		"procfs":                     {root + proc, 22},
		"procfs, hidepid=0":          {root + "22 21 0:21 / /proc rw - proc proc rw,hidepid=0\n", 22},
		"procfs, hidepid=off":        {root + "22 21 0:21 / /proc rw - proc proc rw,hidepid=off\n", 22},
		"a hiding mount not on top":  {root + hiding + proc, 22},
		"a hiding mount at its path": {root + proc + "23 22 0:22 / /proc/sys ro - proc proc rw,hidepid=2\n", 22},
	} {
		if err := procMountShowsAll(strings.NewReader(tc.mountinfo), tc.id); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	for name, tc := range map[string]struct {
		mountinfo string
		id        uint64
	}{
		"hidepid=2":         {root + "22 21 0:21 / /proc rw - proc proc rw,hidepid=2\n", 22},
		"hidepid=invisible": {root + "22 21 0:21 / /proc rw - proc proc rw,hidepid=invisible\n", 22},
		"subset=pid":        {root + "22 21 0:21 / /proc rw - proc proc rw,subset=pid\n", 22},
		// A MOUNT MOVED ON TOP KEEPS ITS PLACE IN THE LIST: judged by its id, listed first.
		"a hiding mount moved on top": {root + hiding + proc, 40},
		"a tmpfs on top":              {root + proc + "31 22 0:31 / /proc rw - tmpfs tmpfs rw\n", 31},
		"an id not listed":            {root + proc, 99},
		"an id listed elsewhere":      {root + proc, 21},
		"a procfs at another path":    {root + proc + "50 21 0:50 / /mnt/proc rw - proc proc rw\n", 50},
	} {
		if err := procMountShowsAll(strings.NewReader(tc.mountinfo), tc.id); err == nil {
			t.Errorf("%s was read", name)
		}
	}
}

// THIS GUEST'S OWN /PROC is judged by what the kernel says it resolves to, and a test host's
// shows every process.
func TestThisHostsProcIsRead(t *testing.T) {
	t.Parallel()

	if err := procShowsAll(); err != nil {
		t.Errorf("procShowsAll on this host: %v", err)
	}
}
