//go:build linux

package guestmicrovm

import (
	"strings"
	"testing"
)

// THE MOUNT ON TOP AT /PROC IS JUDGED: procfs with no option that hides a process is read; one
// that hides (hidepid, subset), a later mount over it that does, or something else on top is
// refused.
func TestOnlyAProcThatHidesNothingIsRead(t *testing.T) {
	t.Parallel()

	const (
		root   = "21 1 0:20 / / rw,relatime - overlay overlay rw\n"
		proc   = "22 21 0:21 / /proc rw,nosuid,nodev,noexec,relatime - proc proc rw\n"
		hidden = "30 22 0:30 / /proc rw,relatime - proc proc rw,hidepid=2\n"
	)

	for name, mountinfo := range map[string]string{
		"procfs":                 root + proc,
		"procfs, hidepid=0":      root + "22 21 0:21 / /proc rw - proc proc rw,hidepid=0\n",
		"procfs, hidepid=off":    root + "22 21 0:21 / /proc rw - proc proc rw,hidepid=off\n",
		"another mount under it": root + "23 22 0:22 / /proc/sys ro - proc proc rw,hidepid=2\n" + proc,
	} {
		if err := procMountShowsAll(strings.NewReader(mountinfo)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	for name, mountinfo := range map[string]string{
		"hidepid=2":          root + "22 21 0:21 / /proc rw - proc proc rw,hidepid=2\n",
		"hidepid=invisible":  root + "22 21 0:21 / /proc rw - proc proc rw,hidepid=invisible\n",
		"subset=pid":         root + "22 21 0:21 / /proc rw - proc proc rw,subset=pid\n",
		"a hiding overmount": root + proc + hidden,
		"a tmpfs overmount":  root + proc + "31 22 0:31 / /proc rw - tmpfs tmpfs rw\n",
		"no /proc":           root,
	} {
		if err := procMountShowsAll(strings.NewReader(mountinfo)); err == nil {
			t.Errorf("%s was read", name)
		}
	}
}
