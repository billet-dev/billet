//go:build !linux

package host

import (
	"errors"

	"github.com/billet-dev/billet/internal/jailuid"
)

// processesOutside cannot prove anything off Linux, where no Firecracker node runs.
func processesOutside(jailuid.Range) error {
	return errors.New("no Firecracker node runs on this platform, so nothing here can prove its uids unused")
}
