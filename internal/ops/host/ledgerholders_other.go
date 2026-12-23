//go:build !linux

package host

import (
	"context"
	"errors"
)

// ledgerHolders has no /proc to read here, and could not tell is not nobody.
func ledgerHolders(context.Context, string) ([]ledgerHolder, error) {
	return nil, errors.New("which processes have a file open is read from /proc, which this platform has not")
}
