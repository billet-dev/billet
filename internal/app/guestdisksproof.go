package app

import (
	"context"
	"log/slog"

	"github.com/junioryono/billet/deploy"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/metrics"
)

// familyNodeGuestDisksRuleMissing is how many of this billet's guest-disks rule lines the
// rule the host's udev reads lacks.
const familyNodeGuestDisksRuleMissing = "billet_node_guest_disks_rule_missing_lines"

var nodeGuestDisksFamilies = []metrics.Family{
	{Name: familyNodeGuestDisksRuleMissing,
		Help: "How many lines of this billet's guest-disks udev rule the rule this host's udev reads lacks " +
			"(#1719): 0 when it keeps every class of guest disk from the host's probe, every line when no " +
			"rule is installed. Absent on a node that is not Firecracker's, and when the rule could not be read."},
}

// guestDisksRulePaths is where the node looks for the rule, in udev's order; a test names others.
var guestDisksRulePaths = deploy.GuestDisksRuleSearch

// GuestDisksMetrics is whether the host's udev keeps guests' disks from its probe, read at
// every scrape from the host's own rule files. A node that is not Firecracker's reports
// none, and a rule that could not be read reports none, never a rule that holds.
func (n *Node) GuestDisksMetrics() MetricsSource {
	cfg := n.cfg

	return MetricsSource{
		name:     "guest_disks",
		families: nodeGuestDisksFamilies,
		read: func(context.Context) (metrics.Snapshot, error) {
			return guestDisksSnapshot(cfg, guestDisksRulePaths)
		},
	}
}

func guestDisksSnapshot(cfg *config.Config, paths []string) (metrics.Snapshot, error) {
	if cfg.Node == nil || cfg.Node.Provider != config.ProviderFirecracker {
		return metrics.Snapshot{}, nil
	}

	_, missing, err := deploy.GuestDisksRuleInstalled(paths)
	if err != nil {
		return nil, err
	}

	return metrics.Snapshot{familyNodeGuestDisksRuleMissing: {{Value: float64(len(missing))}}}, nil
}

// logGuestDisksRule says at a Firecracker node's start, at error level, that the host's udev
// reads what guests write to billet's disks when its rule lacks any line this billet ships,
// and at warning level when the rule could not be read. It refuses nothing: a refusal of
// untrusted work on such a host needs the plane to know of it, which is #1761's.
func logGuestDisksRule(cfg *config.Config, log *slog.Logger, paths []string) {
	if cfg.Node == nil || cfg.Node.Provider != config.ProviderFirecracker {
		return
	}

	path, missing, err := deploy.GuestDisksRuleInstalled(paths)

	switch {
	case err != nil:
		log.Warn("could not tell whether this host's udev keeps guests' disks from its probe", "rule", path,
			"error", err)
	case len(missing) > 0:
		log.Error("this host's udev reads what guests write to billet's disks as its own (blkid's /dev/disk "+
			"links, LVM, md): its guest-disks rule lacks lines this billet ships; converge the host role or "+
			"install the package", "rule", path, "missing", missing)
	}
}
