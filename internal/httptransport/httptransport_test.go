package httptransport

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"testing"
)

// ANOTHER TEST'S SERVER ENDING TAKES NO CONNECTION FROM THE SHARED TRANSPORT (#2590): the
// second request goes on the first's connection, which the default transport would have
// closed.
func TestAnotherServersCloseLeavesTheSharedPool(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	client := &http.Client{Transport: Shared()}

	ask := func() bool {
		reused := false
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
		})

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}

		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatal(err)
		}

		if err := resp.Body.Close(); err != nil {
			t.Fatal(err)
		}

		return reused
	}

	if ask() {
		t.Fatal("the first request reused a connection, so this proves nothing")
	}

	httptest.NewServer(http.NotFoundHandler()).Close()

	if !ask() {
		t.Error("another server's Close took the shared transport's idle connection")
	}
}
