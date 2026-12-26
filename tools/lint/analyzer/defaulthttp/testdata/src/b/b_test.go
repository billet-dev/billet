package b

import (
	"net/http"
	"testing"
)

// QUIET IN A TEST: nothing in this test binary serves through httptest, so nothing closes the
// shared transport behind it.
func TestLive(t *testing.T) {
	_, _ = http.Get("https://example.invalid")
	_ = &http.Client{}
}
