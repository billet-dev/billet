package node

import (
	"context"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// familySizer is a host whose store says each golden family's size.
type familySizer struct {
	*launchingHost

	disks []provider.GoldenDisk
}

func (s *familySizer) GoldenDisks(context.Context) ([]provider.GoldenDisk, error) {
	return s.disks, nil
}

func (s *familySizer) ReclaimGolden(context.Context, string) error { return nil }

// A HOST SAYS EACH GOLDEN FAMILY'S SIZE AS ITS STORE SAID IT (#516 stage 4), and none for a size that is no
// size.
func TestAHostSaysWhatItsStoreHolds(t *testing.T) {
	t.Parallel()

	r, host := launchingRunner(t, nil)
	r.provider = &familySizer{launchingHost: host,
		disks: []provider.GoldenDisk{{Builder: "a", Bytes: 8 << 30}, {Builder: "b", Bytes: -1}}}

	var disks nodeapi.WorkspaceResult
	if err := r.goldenDisks(t.Context(), &disks); err != nil {
		t.Fatalf("goldenDisks: %v", err)
	}

	if len(disks.Disks) != 2 || disks.Disks[0].Bytes != 8<<30 || disks.Disks[1].Bytes != 0 {
		t.Errorf("the families are said as %+v, want a's 8 GiB and none of b's", disks.Disks)
	}
}
