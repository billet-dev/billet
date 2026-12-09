package helper

import (
	"net/http"
	"net/http/httptest"
)

// Serve stands a server up for a test, as a fake of a remote API does.
func Serve() *httptest.Server { return httptest.NewServer(http.NotFoundHandler()) }
