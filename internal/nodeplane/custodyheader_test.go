package nodeplane_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
)

// A REGISTRATION RECORDS ITS CUSTODY HASH FROM ITS HEADER (#2332), and a registration with none,
// or with one that is not a hash, records nothing.
func TestARegistrationRecordsItsCustodyHash(t *testing.T) {
	t.Parallel()

	hash := sha256.Sum256([]byte("a custody secret"))

	for _, tc := range []struct {
		name, header string
		want         bool
	}{
		{name: "a hash", header: hex.EncodeToString(hash[:]), want: true},
		{name: "none"},
		{name: "not a hash", header: "not-hex"},
	} {
		log := slog.New(slog.DiscardHandler)
		p := nodeplane.New(log, deployment, time.Minute)

		srv := httptest.NewServer(nodeplane.Handler(log, p, &fakeStore{}, nil))
		t.Cleanup(srv.Close)

		body, err := json.Marshal(nodeapi.RegisterRequest{
			Version: nodeapi.Version, Node: "n1", Provider: config.ProviderDocker,
			Deployment: deployment, Incarnation: "first", VCPU: 8, Memory: 32 * config.GiB,
		})
		if err != nil {
			t.Fatalf("%s: marshal: %v", tc.name, err)
		}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/v1/register",
			bytes.NewReader(body))
		if err != nil {
			t.Fatalf("%s: request: %v", tc.name, err)
		}

		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(nodeapi.HeaderIncarnation, "first")

		if tc.header != "" {
			req.Header.Set(nodeapi.HeaderCustodyHash, tc.header)
		}

		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("%s: register: %v", tc.name, err)
		}

		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: register answered %d", tc.name, resp.StatusCode)
		}

		got, ok := p.CustodyHashForTest("n1", "first")
		if ok != tc.want || (tc.want && got != hash) {
			t.Errorf("%s: the plane recorded %x (%v), want recorded %v", tc.name, got, ok, tc.want)
		}
	}
}
