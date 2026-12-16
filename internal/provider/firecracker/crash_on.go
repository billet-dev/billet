//go:build billetcrash

package firecracker

import (
	"os"

	"golang.org/x/sys/unix"
)

// crashAt kills this process with SIGKILL at step when BILLET_CRASH_AT names it, in a build
// with the billetcrash tag that only the real crash matrix makes (#514): nothing deferred
// runs, and nothing but what is already durable survives.
//
// A RECEIPT FIRST, where BILLET_CRASH_RECEIPT names a file: the step and the matrix's nonce
// (BILLET_CRASH_NONCE), written and synced, so the matrix credits a death to this step alone
// and never to a SIGKILL from anywhere else.
func crashAt(step crashStep) {
	at := os.Getenv("BILLET_CRASH_AT")
	if at == "" || at != string(step) {
		return
	}

	// A RECEIPT NOT WRITTEN is a death the matrix does not credit, so its errors are its own.
	if path := os.Getenv("BILLET_CRASH_RECEIPT"); path != "" {
		//nolint:gosec // the matrix names its own file, in a build only the matrix makes
		if f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
			_, _ = f.WriteString(string(step) + " " + os.Getenv("BILLET_CRASH_NONCE") + "\n") //nolint:errcheck // as said above
			_ = f.Sync()                                                                      //nolint:errcheck // as said above
			_ = f.Close()
		}
	}

	// A KILL OF ITSELF THAT FAILED leaves the step uncrashed, which the matrix's run sees.
	_ = unix.Kill(unix.Getpid(), unix.SIGKILL) //nolint:errcheck // nothing is left to answer it to
}
