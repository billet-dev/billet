//go:build !linux

package firecracker

import "errors"

// errNoVMMNamespace is a host whose VMMs have no mount namespace billet can join.
var errNoVMMNamespace = errors.New("firecracker: a VMM's mount namespace is joined only on Linux")

func mountInVMM(int, string, string, int, int) error { return errNoVMMNamespace }

func unmountInVMM(int, string) error { return errNoVMMNamespace }

func scratchMountedIn(string, string, string) error { return errNoVMMNamespace }

func mountResumeScratch(string, string, int, int) error { return errNoVMMNamespace }
