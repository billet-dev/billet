package edge

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/billet-dev/billet/internal/application"
)

// EVERY REQUEST CARRIES WHERE IT CAME FROM, as this edge saw it, for the audit (#1029):
// an IP address as billet writes one, a mapped IPv4 address as itself, a zone left off,
// and nothing for a peer that is no IP address. No forwarded header is read.
func TestARequestCarriesWhereItCameFrom(t *testing.T) {
	t.Parallel()

	s := &Server{}

	for remote, want := range map[string]string{
		"203.0.113.9:4321":         "203.0.113.9",
		"[2001:db8::7]:443":        "2001:db8::7",
		"[::ffff:203.0.113.9]:443": "203.0.113.9",
		"[fe80::1%eth0]:443":       "fe80::1",
		"@":                        "",
		"guest said this":          "",
		"[::1]:80":                 "::1",
	} {
		var got string

		h := s.guarded(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			got = application.SourceFrom(r.Context())
		}))

		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/application", http.NoBody)
		r.RemoteAddr = remote
		r.Header.Set("X-Forwarded-For", "198.51.100.1")

		h.ServeHTTP(httptest.NewRecorder(), r)

		if got != want {
			t.Errorf("a request from %q carried %q, want %q", remote, got, want)
		}
	}
}
