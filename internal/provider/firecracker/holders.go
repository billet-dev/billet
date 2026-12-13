package firecracker

import (
	"github.com/billet-dev/billet/internal/guestcheckout"
	"github.com/billet-dev/billet/internal/workspace"
)

// homeHolders are the processes holding a workspace's owner's home, as its guest named them (#514
// (d)): workspace.Holders, named here apart since this package's own words for a workspace's id
// are its parameters' name.
type homeHolders = workspace.Holders

// holdersOf is the holders a guest's barrier named in report, as the plane reads them: none where
// it named none, or named what workspace.Holders would not hold, which the guest's reader refuses
// before this is asked.
func holdersOf(report guestcheckout.Report) homeHolders {
	h := homeHolders{More: report.HoldersMore}
	for _, one := range report.Holders {
		h.Named = append(h.Named, workspace.Holder{PID: one.PID, User: one.User, Command: one.Command, Path: one.Path})
	}

	if h.Check() != nil {
		return homeHolders{}
	}

	return h
}

// endedOf is the holders a guest's barrier said a refused suspend ended (#1685), as holdersOf reads
// those it named: none where it named none, or named what workspace.Holders would not hold.
func endedOf(report guestcheckout.Report) homeHolders {
	return holdersOf(guestcheckout.Report{Holders: report.Ended, HoldersMore: report.EndedMore})
}

// decodeHomeHolders reads holders as workspace.Holders.Encode wrote them.
func decodeHomeHolders(s string) (homeHolders, error) { return workspace.DecodeHolders(s) }
