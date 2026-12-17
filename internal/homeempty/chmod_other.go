//go:build !linux

package homeempty

import "golang.org/x/sys/unix"

// chmodPinned makes dir's directory name its owner's (0700), following no link: where fchmodat
// takes AT_SYMLINK_NOFOLLOW, as BSDs' does. A node empties a home on Linux alone; this is for tests.
func chmodPinned(dir int, name string, _ *unix.Stat_t) error {
	return unix.Fchmodat(dir, name, 0o700, unix.AT_SYMLINK_NOFOLLOW)
}
