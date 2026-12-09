//go:build !linux

package retirement

import "os"

// lockHolder cannot say who holds a lock where there is no /proc/locks.
func lockHolder(*os.File) string {
	return "another process (who could not be told on this platform)"
}
