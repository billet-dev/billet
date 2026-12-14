//go:build !linux

package egress

import (
	"context"
	"errors"
)

// ReadMainExit is could-not-tell off Linux, where no guest is routed by main.
func ReadMainExit() (MainExit, error) {
	return MainExit{}, errors.New("egress: this platform has no main table to read")
}

// ReadStorageTables is could-not-tell off Linux, where no guest is routed by main.
func ReadStorageTables(context.Context) ([]string, error) {
	return nil, errors.New("egress: this platform has no route tables to read")
}

// readStorageTables is ReadStorageTables, off Linux.
func readStorageTables(ctx context.Context, _ runFunc) ([]string, error) {
	return ReadStorageTables(ctx)
}
