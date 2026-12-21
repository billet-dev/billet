package host

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
)

// BILLET CHECK NAMES A GOLDEN ITS NODE REFUSED FOR ITS ROOT, WHY, AND THE COMMAND THAT ASKS FOR IT AGAIN, WITH THE
// FLAGS IT CANNOT REPEAT (#516 stage 4c), and promises a reserved size only where one was recorded.
func TestBilletCheckNamesARefusedGoldenAndWhatAsksForItAgain(t *testing.T) {
	t.Parallel()

	const cmd = "billet workspaces goldens build --scope acme/app --image ubuntu@g1 --vcpu 2 --memory 4GiB --plain"

	for _, c := range []struct {
		g           alloc.RefusedGolden
		says, never string
	}{
		{alloc.RefusedGolden{ID: "g1", Image: "ubuntu@g1", Reason: "root_over_reservation", Needed: 12 << 30,
			Reserved: 8 << 30, Learned: true, Command: cmd + " (adding the --ref"},
			"needs 12GiB, past the 8GiB its build reserved, which the next build of its image reserves; ask for it " +
				"again with " + cmd + " (adding the --ref", "not recorded"},
		{alloc.RefusedGolden{ID: "g2", Image: "ubuntu@g1", Reason: "root_over_reservation", Needed: 12 << 30,
			Reserved: 8 << 30, Command: cmd}, "which was not recorded", "the next build of its image reserves"},
		{alloc.RefusedGolden{ID: "g3", Image: "ubuntu@g1", Reason: "store_mismatch", Store: "ceph:a/b"},
			"not on the store it was placed in, ceph:a/b; its tier's controller asks for it again", "needs"},
		{alloc.RefusedGolden{ID: "g4", Image: "ubuntu@g1", Reason: "root_unheld", Command: cmd},
			"holds no build's root", "needs"},
	} {
		line := refusedGoldenLine(&c.g)
		if !strings.HasPrefix(line, "storage  golden "+c.g.ID+" (ubuntu@g1) failed: ") ||
			!strings.Contains(line, c.says) || strings.Contains(line, c.never) {
			t.Errorf("%s: billet check says %q, want it to say %q and never %q", c.g.ID, line, c.says, c.never)
		}
	}
}
