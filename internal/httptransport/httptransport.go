// Package httptransport is the one HTTP transport billet's own clients share where they
// need nothing of their own.
//
// NEVER http.DefaultTransport, though the two are set alike: every httptest.Server's Close
// closes the default's idle connections, so a client of billet's that used it lost a
// request it had just taken a pooled connection for whenever another test's server in the
// same binary ended (#2590). billetlint's defaulthttp refuses a client that names no
// transport. A leaf of the standard library.
package httptransport

import "net/http"

var shared = clone()

// Shared is the transport, one pool for the process, never closed or changed by a caller:
// one that needs other settings takes a Clone.
func Shared() *http.Transport { return shared }

func clone() *http.Transport {
	//nolint:errcheck // net/http's own type, read before anything could replace it.
	return http.DefaultTransport.(*http.Transport).Clone()
}
