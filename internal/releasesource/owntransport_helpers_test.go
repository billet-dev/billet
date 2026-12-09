package releasesource

import "net/http"

// ownTransport is a transport of this test binary's own, which no httptest.Server's
// Close empties: every one empties net/http's shared transport, and a request a test
// had just taken a pooled connection for then fails (#1763).
var (
	ownTransport = &http.Transport{Proxy: http.ProxyFromEnvironment}
)
