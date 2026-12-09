package c

import (
	"net/http"
	"testing"

	"helper"
)

// A SERVER A HELPER STARTS closes the shared transport as surely as one the test
// starts, so a package that imports httptest only through a helper is judged too.
func TestThroughAHelper(t *testing.T) {
	server := helper.Serve()
	defer server.Close()

	_, _ = http.DefaultClient.Get(server.URL) // want `http.DefaultClient uses net/http's shared transport`
}
