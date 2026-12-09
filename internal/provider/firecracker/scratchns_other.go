//go:build !linux

package firecracker

import "errors"

// errNoVMMNamespace is a host whose VMMs have no mount namespace billet can join.
var errNoVMMNamespace = errors.New("firecracker: a VMM's mount namespace is joined only on Linux")

func mountInVMM(int, vmmIdentity, string, string, int, int) error { return errNoVMMNamespace }

func unmountInVMM(int, vmmIdentity, string) error { return errNoVMMNamespace }

func vmmRootOf(int, vmmIdentity) (string, func(), error) { return "", nil, errNoVMMNamespace }

func scratchMountedIn(string, string, string) error { return errNoVMMNamespace }

func mountResumeScratch(string, string, int, int) error { return errNoVMMNamespace }
