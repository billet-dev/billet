//go:build billetcrash

package firecracker

import (
	"os"

	"golang.org/x/sys/unix"
)

// crashAt kills this process with SIGKILL at step when BILLET_CRASH_AT names it, in a build
// with the billetcrash tag that only the real crash matrix makes (#514): nothing deferred
// runs, and nothing but what is already durable survives.
func crashAt(step crashStep) {
	if os.Getenv("BILLET_CRASH_AT") == string(step) {
		_ = unix.Kill(unix.Getpid(), unix.SIGKILL)
	}
}
