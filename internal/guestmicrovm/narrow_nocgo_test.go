//go:build linux && (amd64 || arm64) && !cgo

package guestmicrovm

// builtWithCgo says this test binary was built with cgo; it was not, as billet is not.
const builtWithCgo = false
