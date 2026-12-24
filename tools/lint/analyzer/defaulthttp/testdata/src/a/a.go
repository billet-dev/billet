package a

import (
	"net/http"
	"time"
)

// THE PACKAGE'S OWN CODE RUNS IN ITS TESTS' BINARY, so it is judged as they are.
var Client = http.DefaultClient // want `http.DefaultClient uses net/http's shared transport`

func read() *http.Client {
	return &http.Client{Timeout: time.Second} // want `an http.Client with no Transport`
}

var own = &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}
