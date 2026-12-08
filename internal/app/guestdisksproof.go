package app

import (
	"context"
	"log/slog"

	"github.com/junioryono/billet/deploy"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/metrics"
)

// familyNodeGuestDisksRuleDifferences is how far the guest-disks rules the host's udev reads
// are from the ones this billet ships.
const familyNodeGuestDisksRuleDifferences = "billet_node_guest_disks_rule_differences"

var nodeGuestDisksFamilies = []metrics.Family{
	{Name: familyNodeGuestDisksRuleDifferences,
		Help: "How many differences there are between the guest-disks udev rules this host's udev reads and " +
			"the ones this billet ships (#1719): a line missing, a line added, or the lines out of order, " +
			"each a difference; 0 when every class of guest disk is kept from the host's probe. Absent on a " +
			"node that is not Firecracker's, and when a rule could not be read."},
}

// GuestDisksMetrics is whether the host's udev keeps guests' disks from its probe, read at
// every scrape from the host's own rule files. A node that is not Firecracker's reports
// none, and a rule that could not be read reports none, never a rule that holds.
func (n *Node) GuestDisksMetrics() MetricsSource {
	cfg := n.cfg

	return MetricsSource{
		name:     "guest_disks",
		families: nodeGuestDisksFamilies,
		read: func(context.Context) (metrics.Snapshot, error) {
			return guestDisksSnapshot(cfg, deploy.GuestDisksRuleFiles())
		},
	}
}

func guestDisksSnapshot(cfg *config.Config, files []deploy.GuestDisksRuleFile) (metrics.Snapshot, error) {
	if cfg.Node == nil || cfg.Node.Provider != config.ProviderFirecracker {
		return metrics.Snapshot{}, nil
	}

	differences := 0
	for _, file := range files {
		_, found, err := deploy.JudgeGuestDisksRule(file)
		if err != nil {
			return nil, err
		}
		differences += len(found)
	}

	return metrics.Snapshot{familyNodeGuestDisksRuleDifferences: {{Value: float64(differences)}}}, nil
}

// logGuestDisksRules says at a Firecracker node's start, at error level, each guest-disks
// rule the host's udev reads that is not the one this billet ships, and at warning level one
// that could not be read. It refuses nothing: a refusal of untrusted work on such a host
// needs the plane to know of it, which is #1761's.
func logGuestDisksRules(cfg *config.Config, log *slog.Logger, files []deploy.GuestDisksRuleFile) {
	if cfg.Node == nil || cfg.Node.Provider != config.ProviderFirecracker {
		return
	}

	for _, file := range files {
		path, differences, err := deploy.JudgeGuestDisksRule(file)

		switch {
		case err != nil:
			log.Warn("could not tell whether this host's udev keeps guests' disks from its probe", "rule", file.Name,
				"file", path, "error", err)
		case len(differences) > 0:
			log.Error("this host's udev may read what guests write to billet's disks as its own (blkid's "+
				"/dev/disk links, LVM, md): its guest-disks rule is not this billet's", "rule", file.Name,
				"file", path, "differences", differences, "remedy", deploy.GuestDisksRemedy(path))
		}
	}
}

// directLoopsProved reports whether the node may hand guests direct-I/O loops over their
// roots: only while every guest-disks rule the host's udev reads is the one this billet
// ships, whose loop line keeps a loop over a billet volume from blkid and LVM's and md's
// activation. Anything else, could-not-tell included, keeps the volumes handed straight,
// as the setting's being off would, and says why at error level.
func directLoopsProved(log *slog.Logger, files []deploy.GuestDisksRuleFile) bool {
	for _, file := range files {
		path, differences, err := deploy.JudgeGuestDisksRule(file)
		if err != nil || len(differences) > 0 {
			log.Error("node.firecracker.root_pool.direct_loops is set, and this node hands its guests their "+
				"volumes instead of loops: the host's guest-disks rules are not proved the ones this billet ships, "+
				"and a loop over a guest's root without them lets the host's LVM activate what the guest wrote",
				"rule", file.Name, "file", path, "differences", differences, "error", err,
				"remedy", deploy.GuestDisksRemedy(path))

			return false
		}
	}

	return true
}
