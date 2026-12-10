package config

import "fmt"

// TierStart is how a tier's runners start (#939): booted cold, or restored from a golden of the
// tier's image, a fork of it in a network namespace of its own (ADR-060).
type TierStart string

const (
	// StartCold boots every runner from its image, as a tier always did; the zero value.
	StartCold TierStart = "cold"
	// StartSnapshot restores each runner from the tier's golden where its node holds one, and boots
	// it cold where it does not or its fork was never released.
	StartSnapshot TierStart = "snapshot"
)

// RunnerGoldenScopePrefix begins the scope of a golden a tier's runner is forked from (#939), its
// one spelling: the ledger records a runner golden under it, and a node forks a runner only from a
// golden whose scope begins with it (ADR-060).
const RunnerGoldenScopePrefix = "runner:"

// RunnerGoldenScope is the scope of the golden tier's runners are forked from.
func RunnerGoldenScope(tier string) string { return RunnerGoldenScopePrefix + tier }

// Forks says the tier's runners start from its golden.
func (t Tier) Forks() bool { return t.Start == StartSnapshot }

// StartErrors refuses a start a tier's runners could never take, saying why, so a tier never starts
// cold while its file says otherwise.
func (t Tier) StartErrors(where string) []error {
	switch t.Start {
	case "", StartCold:
		return nil
	case StartSnapshot:
	default:
		return []error{fmt.Errorf("%s: start %q is not %q or %q", where, t.Start, StartCold, StartSnapshot)}
	}

	var errs []error

	if providers := t.AcceptableProviders(); len(providers) != 1 || providers[0] != ProviderFirecracker ||
		t.GuestOS != GuestLinux {
		errs = append(errs, fmt.Errorf("%s: start: snapshot needs a Linux Firecracker tier and no other backend, "+
			"whose node restores a golden's fork", where))
	}

	// A TERMINAL IS DIALLED ON ITS GUEST'S OWN PORT, which a runner's fork never is (ADR-060); hold_on_failure
	// and ssh both need it.
	if t.Attachable() {
		errs = append(errs, fmt.Errorf("%s: start: snapshot cannot take debug.attach (nor its ssh or "+
			"hold_on_failure): a runner's fork is dialled at its hold alone, so its terminal could never be "+
			"opened", where))
	}

	// A FORK'S ROOT IS ITS GOLDEN'S, sized when it was built: a restore cannot give it another.
	if t.Disk > 0 {
		errs = append(errs, fmt.Errorf("%s: start: snapshot cannot take disk: a runner's fork runs on its golden's "+
			"root, which a restore cannot resize", where))
	}

	return errs
}

// startServerErrors refuses a tier that forks on a control plane with no server.workspaces, whose
// golden store and controller build, keep and copy its golden (#939).
func (c *Config) startServerErrors() []error {
	if c.Server == nil || c.Server.Workspaces != nil {
		return nil
	}

	var errs []error

	for i := range c.Tiers {
		if c.Tiers[i].Forks() {
			errs = append(errs, fmt.Errorf("tiers[%d] (%s): start: snapshot needs server.workspaces, whose golden "+
				"store and controller build its golden", i, c.Tiers[i].Label))
		}
	}

	return errs
}
