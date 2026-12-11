package nodeplane

import (
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// GUEST DISKS ARE TAKEN ONLY FROM A PAIRING AT VersionGuestDisks, AND ONLY A STATE (#1761): below it
// the field is not one the pairing can mean, and a word that is not a state is a node that did
// not say. Either becomes nothing, which placement refuses an untrusted runner at the wire and
// does not judge below it; never a state the node did not claim.
func TestGuestDisksAreTakenOnlyFromAPairingThatHasThem(t *testing.T) {
	t.Parallel()

	for negotiated := nodeapi.MinVersion; negotiated < nodeapi.VersionGuestDisks; negotiated++ {
		if got := negotiatedGuestDisks(config.GuestDisksHolds, negotiated); got != "" {
			t.Errorf("a registration negotiated at wire %d supplied guest disks %q", negotiated, got)
		}
	}

	for _, tc := range []struct{ in, want config.GuestDisks }{
		{config.GuestDisksHolds, config.GuestDisksHolds},
		{config.GuestDisksDiffers, config.GuestDisksDiffers},
		{config.GuestDisksAbsent, config.GuestDisksAbsent},
		{config.GuestDisksUnread, config.GuestDisksUnread},
		{config.GuestDisksNotApplicable, config.GuestDisksNotApplicable},
		{"", ""}, {"HOLDS", ""}, {" holds", ""}, {"fine", ""},
	} {
		if got := negotiatedGuestDisks(tc.in, nodeapi.VersionGuestDisks); got != tc.want {
			t.Errorf("negotiatedGuestDisks(%q) at wire %d = %q, want %q", tc.in, nodeapi.VersionGuestDisks, got,
				tc.want)
		}
	}
}
