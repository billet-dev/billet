//go:build !linux

package thinpool

import "errors"

// kernelLoopBacking has no loop devices to read where there is no Linux.
func kernelLoopBacking(string) (string, bool, error) {
	return "", false, errors.New("thinpool: loop devices are Linux's")
}
