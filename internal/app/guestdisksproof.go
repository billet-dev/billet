package app

import (
	"context"
	"log/slog"
	"sync"

	"github.com/billet-dev/billet/deploy"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/metrics"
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

// directLoopsVerdict is whether the node may hand guests direct-I/O loops over their roots,
// and when not, which rule said so.
type directLoopsVerdict struct {
	ok          bool
	rule, file  string
	differences []string
	err         error
}

// judgeDirectLoops: only while every guest-disks rule the host's udev reads is the one this
// billet ships, whose loop line keeps a loop over a billet volume from blkid and LVM's and
// md's activation. Anything else, could-not-tell included, is a no.
func judgeDirectLoops(files []deploy.GuestDisksRuleFile) directLoopsVerdict {
	for _, file := range files {
		path, differences, err := deploy.JudgeGuestDisksRule(file)
		if err != nil || len(differences) > 0 {
			return directLoopsVerdict{rule: file.Name, file: path, differences: differences, err: err}
		}
	}

	return directLoopsVerdict{ok: true}
}

// NodeGuestDisks is what a node of cfg says of its host's guest-disks rules at a
// registration (#1761), judged afresh each time, so a rule a converge installed is said by
// the next one: the first rule that is not this billet's decides, an unread one is
// could-not-tell, and a node whose provider hands guests no host block device says the rule
// is not its to judge.
func NodeGuestDisks(cfg *config.Config, files []deploy.GuestDisksRuleFile) config.GuestDisks {
	if cfg.Node == nil || cfg.Node.Provider != config.ProviderFirecracker {
		return config.GuestDisksNotApplicable
	}

	v := judgeDirectLoops(files)

	switch {
	case v.ok:
		return config.GuestDisksHolds
	case v.err != nil:
		return config.GuestDisksUnread
	case v.file == "":
		return config.GuestDisksAbsent
	default:
		return config.GuestDisksDiffers
	}
}

// nodeGuestDisksReader is what a node of cfg judges its host's guest-disks rules with at each
// registration and each turn of its poll loop (#1761): a Firecracker node's alone, nil for any
// other, which hands guests no host block device and so says nothing; saying not_applicable
// would cost every such node a second registration at each start for a word nothing reads.
func nodeGuestDisksReader(cfg *config.Config) func() config.GuestDisks {
	if cfg.Node == nil || cfg.Node.Provider != config.ProviderFirecracker {
		return nil
	}

	return func() config.GuestDisks { return NodeGuestDisks(cfg, deploy.GuestDisksRuleFiles()) }
}

// newDirectLoopsGate is the proof a node with direct_loops asks before each loop it makes
// (thinroot's WithDirectLoops), judged afresh every time, so a rule removed or changed after
// the node started stops the next loop. It says each change of its answer once: at error
// level when guests are handed their volumes, at info level when loops are made again.
func newDirectLoopsGate(log *slog.Logger, files func() []deploy.GuestDisksRuleFile) func() bool {
	var mu sync.Mutex

	said := 0 // 1 once a yes was said, 2 once a no was.

	return func() bool {
		v := judgeDirectLoops(files())

		mu.Lock()
		defer mu.Unlock()

		state := 2
		if v.ok {
			state = 1
		}
		if state != said {
			said = state
			if v.ok {
				log.Info("node.firecracker.root_pool.direct_loops is set and the host's guest-disks rules are " +
					"the ones this billet ships, so its guests' roots are direct-I/O loops")
			} else {
				log.Error("node.firecracker.root_pool.direct_loops is set, and this node hands its guests their "+
					"volumes instead of loops: the host's guest-disks rules are not proved the ones this billet ships, "+
					"and a loop over a guest's root without them lets the host's LVM activate what the guest wrote",
					"rule", v.rule, "file", v.file, "differences", v.differences, "error", v.err,
					"remedy", deploy.GuestDisksRemedy(v.file))
			}
		}

		return v.ok
	}
}
