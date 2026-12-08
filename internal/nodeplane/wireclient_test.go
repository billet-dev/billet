package nodeplane_test

import "net/http"

// wireClient is the client the tests post to a plane with, on a transport of its own.
//
// NEVER http.DefaultClient: every httptest.Server's Close closes the idle connections of
// http.DefaultTransport, so a parallel test's server ending breaks a request this test has
// just taken a pooled connection for ("http: CloseIdleConnections called", main's CI on
// 2026-12-08).
var wireClient = &http.Client{Transport: &http.Transport{}}
