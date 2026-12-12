//go:build !linux

package netwatch

import "context"

func watch(context.Context, func(bool)) error { return ErrUnsupported }
