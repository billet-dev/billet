//go:build !linux || !(amd64 || arm64)

package thinpool

import (
	"context"
	"errors"
	"os"
)

// errNoDiscard is a discard where billet's pools do not run.
var errNoDiscard = errors.New("thinpool: discarding a device-mapper volume's blocks needs Linux on amd64 or arm64")

// discardBlocks discards nothing where billet's pools do not run.
func discardBlocks(context.Context, string, string, int64, int64) error {
	return errNoDiscard
}

// openForDiscard opens nothing where billet's pools do not run.
func openForDiscard(string, string) (*os.File, error) {
	return nil, errNoDiscard
}

// discardOpened discards nothing where billet's pools do not run.
func discardOpened(*os.File, string, int64, int64) error {
	return errNoDiscard
}
