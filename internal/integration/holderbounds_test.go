package integration

import (
	"testing"

	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/workspace"
)

// THE PLANE HOLDS A GUEST'S HOLDERS TO THE BOUNDS THE GUEST ANSWERS WITHIN (#514): workspace's
// bounds are guestcheckout's, so nothing the guest may name is refused by the plane, and nothing
// past them is recorded.
func TestTheHoldersBoundsAreTheGuests(t *testing.T) {
	t.Parallel()

	if workspace.MaxHolders != guestcheckout.MaxHolders || workspace.MaxHolderName != guestcheckout.MaxName ||
		workspace.MaxHoldersMore != guestcheckout.MaxCount {
		t.Errorf("the plane holds holders to %d named, names of %d bytes and %d more; the guest answers %d, %d and %d",
			workspace.MaxHolders, workspace.MaxHolderName, workspace.MaxHoldersMore, guestcheckout.MaxHolders,
			guestcheckout.MaxName, guestcheckout.MaxCount)
	}
}
