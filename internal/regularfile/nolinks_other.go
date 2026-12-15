//go:build !linux

package regularfile

import "errors"

// ProbeDirBeneathRoot is Linux's alone: no unit outside Linux opens a path beneath the root this way.
func ProbeDirBeneathRoot(string) error {
	return errors.New("regularfile: opening beneath the root following no link is Linux's alone")
}
