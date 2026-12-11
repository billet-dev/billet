package blockfs

import (
	"fmt"

	"github.com/billet-dev/billet/internal/loopdev"
)

// loopBacking asks the kernel for a loop device's backing (LOOP_GET_STATUS64's lo_rdevice, the
// backing inode's device number, encoded as stat encodes one) through loopdev, billet's one
// reader (#1845). A loop with nothing behind it is not configured.
func loopBacking(loop string) (uint64, bool, error) {
	s, configured, err := loopdev.Read("/dev/" + loop)
	if err != nil {
		return 0, false, fmt.Errorf("ask %s: %w", loop, err)
	}

	return s.RDevice, configured, nil
}
