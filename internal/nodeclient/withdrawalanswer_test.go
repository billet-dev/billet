package nodeclient_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeclient"
)

// ONLY 204 SAYS A RUNNER WAS WITHDRAWN, which is what every control plane that has the route answers a
// withdrawal with. One of an earlier release answers a call that ran out of time with an empty 200, and
// a machine is destroyed on this answer.
func TestOnlyNoContentSaysARunnerWasWithdrawn(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		status int
		body   string
		done   bool
	}{
		"no content":                         {status: http.StatusNoContent, done: true},
		"nothing at all, which is empty 200": {},
		"200 with a body":                    {status: http.StatusOK, body: `{}`},
		"accepted":                           {status: http.StatusAccepted},
		"refused":                            {status: http.StatusForbidden, body: `{"code":"refused"}`},
		"out of time":                        {status: http.StatusGatewayTimeout, body: `{"message":"no answer"}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/register" {
					w.Header().Set("Content-Type", "application/json")

					if err := json.NewEncoder(w).Encode(nodeapi.RegisterResponse{
						Version: nodeapi.Version - 1, LeaseTTLSeconds: 60, PollSeconds: 30,
					}); err != nil {
						t.Errorf("answer the registration: %v", err)
					}

					return
				}

				if r.Method != http.MethodPost || r.URL.Path != "/v1/nodes/n1/leases/l1/runner/remove" {
					t.Errorf("asked %s %s", r.Method, r.URL)
				}

				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}

				if tc.body != "" {
					if _, err := io.WriteString(w, tc.body); err != nil {
						t.Errorf("answer: %v", err)
					}
				}
			}))
			t.Cleanup(srv.Close)

			c, err := nodeclient.New(nodeclient.Options{Base: srv.URL, Node: "n1"})
			if err != nil {
				t.Fatalf("new client: %v", err)
			}

			if err := c.Register(t.Context(), testRegistration()); err != nil {
				t.Fatalf("register: %v", err)
			}

			if err := c.RemoveRunner(t.Context(), "l1", 91, "billet-l1"); (err == nil) != tc.done {
				t.Errorf("RemoveRunner = %v, want done %t", err, tc.done)
			}

			if err := c.EnsureRunnerRemoved(t.Context(), "l1"); (err == nil) != tc.done {
				t.Errorf("EnsureRunnerRemoved = %v, want done %t", err, tc.done)
			}
		})
	}
}
