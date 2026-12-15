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
	if at := os.Getenv("BILLET_CRASH_AT"); at != "" && at == string(step) {
		// A KILL OF ITSELF THAT FAILED leaves the step uncrashed, which the matrix's run sees.
		_ = unix.Kill(unix.Getpid(), unix.SIGKILL) //nolint:errcheck // nothing is left to answer it to
	}
}
