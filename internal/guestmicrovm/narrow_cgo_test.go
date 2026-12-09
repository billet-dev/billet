//go:build linux && (amd64 || arm64) && cgo

package guestmicrovm

// THE RUNTIME'S CGO, which syscall.AllThreadsSyscall refuses under: linked here, so a test
// binary built with cgo has it whatever else it links.
import _ "runtime/cgo"

// builtWithCgo says this test binary was built with cgo, under which syscall.AllThreadsSyscall
// answers ENOTSUP; billet is built without it.
const builtWithCgo = true
