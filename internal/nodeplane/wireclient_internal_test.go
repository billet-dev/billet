package nodeplane

import "net/http"

// wireClient is the client this package's internal tests post to a plane with, on a
// transport of its own: every httptest.Server's Close closes the idle connections of
// http.DefaultTransport, so a parallel test's server ending breaks a request taken on it.
var wireClient = &http.Client{Transport: &http.Transport{}}
