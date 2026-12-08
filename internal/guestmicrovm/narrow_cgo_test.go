//go:build linux && (amd64 || arm64) && cgo

package guestmicrovm

// builtWithCgo says this test binary was built with cgo, under which syscall.AllThreadsSyscall
// answers ENOTSUP; billet is built without it.
const builtWithCgo = true
