// Package netwatch says when the kernel changes this network namespace's addresses or routes
// (#1467): what a node's rules around its workspaces refuse is read from them, and a network the
// host joins between two sweeps would otherwise be reachable until the next one. It says only that
// something changed, or that a notice was lost, never what: a caller reads what it needs again.
//
// A leaf: the standard library and, on Linux, x/sys/unix.
package netwatch

import (
	"context"
	"errors"
)

// ErrUnsupported is a platform with no notice of its addresses' and routes' changes.
var ErrUnsupported = errors.New("netwatch: this platform says nothing of its network changes")

// Watch calls changed each time the kernel says an IPv4 address or route of this network namespace
// changed, and with lost true when a notice may have been lost (the socket overran), which a caller
// answers by reading everything again, until ctx ends. A batch the kernel sent together is one call.
// It answers nil once ctx ends, ErrUnsupported where there is no such notice, and any other error
// when the notices cannot be had any more, which a caller's own sweep then stands in for.
func Watch(ctx context.Context, changed func(lost bool)) error {
	return watch(ctx, changed)
}
