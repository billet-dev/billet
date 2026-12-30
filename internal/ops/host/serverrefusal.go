package host

import (
	"context"
	"log/slog"
)

// ExitLedgerRefuses is the status `billet server` ends with when the ledger refuses its
// release, a newer one having served or migrated it, and for nothing else. The service
// manager keeps it, so a rollback learns from the server itself why it did not come up
// (#2621), where any reading of the ledger by another process would have to guess whether
// that server reads the same one. sysexits.h calls it EX_PROTOCOL; billet and its service
// managers give it no other meaning.
const ExitLedgerRefuses = 76

// startsRead is what a service manager says of a service's starts.
type startsRead interface {
	// LastStart names the newest start of a service, before another is asked for.
	LastStart(ctx context.Context, name string) (string, error)
	// EndedWith reports whether a start after that one ended with status and nothing runs.
	EndedWith(ctx context.Context, name, after string, status int) (bool, error)
}

// refusal is what a rollback knows of a control plane the ledger refuses.
type refusal struct {
	// allowed is a rollback's on a ledger other control planes share.
	allowed bool
	// marked says that before names the server's newest start from before this rollback's.
	marked bool
	before string
	// found is the answer. ProveStable asks again, since a refused server may yet come up.
	found bool
}

// ExcuseRefusedServer implements hostupgrade.Host.
func (h *ledgerHost) ExcuseRefusedServer() { h.refusal.allowed = true }

// ServerRefused implements hostupgrade.Host.
func (h *ledgerHost) ServerRefused() bool { return h.refusal.found }

// mark remembers the server's newest start, so a status from an earlier one is never taken
// for this one's. One that cannot be read excuses nothing.
func (r *refusal) mark(ctx context.Context, starts startsRead, name string) {
	r.marked, r.found = false, false
	if !r.allowed {
		return
	}

	before, err := starts.LastStart(ctx, name)
	if err != nil {
		slog.Default().Warn("could not read the control plane's last start, so it has to come up", "error", err)

		return
	}

	r.marked, r.before = true, before
}

// excuses reports whether the control plane that did not come up said the ledger refuses it.
func (r *refusal) excuses(ctx context.Context, starts startsRead, name string) bool {
	if !r.marked || ctx.Err() != nil {
		return false
	}

	refused, err := starts.EndedWith(ctx, name, r.before, ExitLedgerRefuses)
	if err != nil {
		slog.Default().Warn("could not tell how the control plane ended, so it has to come up", "error", err)

		return false
	}

	r.found = refused

	return refused
}
