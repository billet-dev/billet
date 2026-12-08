//go:build !linux

package usage

import "errors"

// statBacking has no loop to follow: a loop device, and a cgroup's io.stat, are
// Linux's.
func (Reader) statBacking(string) (string, error) {
	return "", errors.New("usage: a loop's backing is read only on Linux")
}
