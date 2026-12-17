//go:build !linux

package homeempty

import (
	"context"
	"errors"
)

// EmptyNFS is Linux's alone: a node elsewhere mounts no EFS home.
func EmptyNFS(context.Context, context.Context, string, int, int64) (Result, error) {
	return Result{}, errors.New("homeempty: an EFS home is emptied only on Linux")
}
