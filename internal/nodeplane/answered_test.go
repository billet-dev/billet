package nodeplane

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A ROUTE THAT WROTE NOTHING IS ANSWERED AN ERROR, never the empty 200 Go sends for it, and one that
// answered keeps its answer.
func TestARouteThatWroteNothingIsAnsweredAnError(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		route http.HandlerFunc
		want  int
		body  string
	}{
		"nothing":  {route: func(http.ResponseWriter, *http.Request) {}, want: http.StatusGatewayTimeout},
		"a status": {route: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }, want: http.StatusNoContent},
		"a body": {route: func(w http.ResponseWriter, _ *http.Request) {
			if _, err := w.Write([]byte("said")); err != nil {
				t.Errorf("write: %v", err)
			}
		}, want: http.StatusOK, body: "said"},
	} {
		rec := httptest.NewRecorder()
		answered(tc.route)(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", http.NoBody))

		if rec.Code != tc.want {
			t.Errorf("a route that wrote %s is answered %d, want %d", name, rec.Code, tc.want)
		}
		// NOTHING ADDED TO WHAT IT SAID, which a later error would be.
		if got := rec.Body.String(); tc.want != http.StatusGatewayTimeout && got != tc.body {
			t.Errorf("a route that wrote %s is answered %q, want %q", name, got, tc.body)
		}
	}
}
