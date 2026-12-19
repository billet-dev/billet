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

// InNFS is Linux's alone, as EmptyNFS is.
func InNFS(context.Context, context.Context, string, int, int64,
	func(context.Context, int) (Result, error),
) (Result, error) {
	return Result{}, errors.New("homeempty: an EFS home is mounted only on Linux")
}
