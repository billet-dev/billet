//go:build !linux || !(amd64 || arm64)

package thinpool

import (
	"errors"
)

// openDiscard opens nothing where billet's pools do not run.
func openDiscard(string, string) (DiscardHandle, error) {
	return nil, errors.New("thinpool: discarding a device-mapper volume's blocks needs Linux on amd64 or arm64")
}
