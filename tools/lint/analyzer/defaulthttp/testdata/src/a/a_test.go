package a

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// EVERY EXPECTATION BELOW IS A USE THE ANALYZER MUST FIND, and the cases after them
// are shapes it must stay quiet about: an analyzer that stopped detecting would
// report zero, which reads exactly like a clean tree.
func TestShared(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	_, _ = http.Get(server.URL)                     // want `http.Get uses net/http's shared transport`
	_, _ = http.Post(server.URL, "text/plain", nil) // want `http.Post uses net/http's shared transport`
	_, _ = http.Head(server.URL)                    // want `http.Head uses net/http's shared transport`
	_, _ = http.PostForm(server.URL, nil)           // want `http.PostForm uses net/http's shared transport`
	_ = http.DefaultClient                          // want `http.DefaultClient uses net/http's shared transport`
	_ = http.DefaultTransport                       // want `http.DefaultTransport uses net/http's shared transport`
	_ = http.DefaultTransport.(*http.Transport)     // want `http.DefaultTransport uses net/http's shared transport`
	_ = &http.Client{}                              // want `an http.Client with no Transport`
	_ = &http.Client{Timeout: time.Second}          // want `an http.Client with no Transport`
	_ = http.Client{Timeout: time.Second}           // want `an http.Client with no Transport`

	// QUIET: a transport of its own, the server's own client, a name that is not a
	// client, and a reasoned suppression.
	_ = &http.Client{Transport: &http.Transport{}, Timeout: time.Second}
	_ = &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}
	if server.Client() == http.DefaultClient || server.Client().Transport != http.DefaultTransport {
		t.Log("compared, not used")
	}
	_ = server.Client()
	_ = http.StatusOK
	//billet:ignore defaulthttp // the test asserts what the shared client does
	_ = http.DefaultClient
}
