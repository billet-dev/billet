//go:build !linux

package unitpath

import "errors"

// openNoLinks is Linux's alone: no unit outside Linux opens a path beneath a root this way.
func openNoLinks(string) error {
	return errors.New("opening beneath the root following no link is Linux's alone")
}
