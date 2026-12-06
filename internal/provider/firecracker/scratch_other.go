//go:build !linux

package firecracker

import "fmt"

// unmountScratch refuses: a scratch is made only on Linux, where dm-crypt is.
func unmountScratch(path string) error {
	return fmt.Errorf("firecracker: the scratch at %s is Linux's, and this host unmounts none", path)
}
