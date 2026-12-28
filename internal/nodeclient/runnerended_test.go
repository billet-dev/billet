package nodeclient_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/billet-dev/billet/internal/node"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeclient"
)

// ONLY A PLAIN "OVER" WITH A PROOF THE NODE KNOWS ENDS A MACHINE: an answer with no body, which is what
// a plane whose call ran out of time sends, is none; and a plane below the version is never asked.
func TestOnlyAPlainAnswerSaysARunnerIsOver(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		version int
		body    string
		status  int
		want    node.RunnerEnd
		asked   int32
		fails   bool
	}{
		"over, completed":   {body: `{"state":"over","cause":"completed"}`, want: node.RunnerEndCompleted, asked: 1},
		"over, removed":     {body: `{"state":"over","cause":"removed"}`, want: node.RunnerEndRemoved, asked: 1},
		"over, unexplained": {body: `{"state":"over"}`, asked: 1},
		"over, newly":       {body: `{"state":"over","cause":"retired"}`, asked: 1},
		"working":           {body: `{"state":"working","cause":"completed"}`, asked: 1},
		"an empty object":   {body: `{}`, asked: 1},
		"no body":           {body: "", asked: 1, fails: true},
		"no content":        {status: http.StatusNoContent, asked: 1},
		"an error":          {body: `{"error":"no"}`, status: http.StatusInternalServerError, asked: 1, fails: true},
		"an older plane": {version: nodeapi.VersionRunnerEnded - 1,
			body: `{"state":"over","cause":"completed"}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			version := tc.version
			if version == 0 {
				version = nodeapi.VersionRunnerEnded
			}

			var asked atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")

				if r.URL.Path == "/v1/register" {
					if err := json.NewEncoder(w).Encode(nodeapi.RegisterResponse{
						Version: version, LeaseTTLSeconds: 60, PollSeconds: 30,
					}); err != nil {
						t.Errorf("answer the registration: %v", err)
					}

					return
				}

				asked.Add(1)

				if r.Method != http.MethodGet || r.URL.Path != "/v1/nodes/n1/leases/l1/runner/ended" {
					t.Errorf("asked %s %s", r.Method, r.URL)
				}

				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}

				if _, err := io.WriteString(w, tc.body); err != nil && tc.body != "" {
					t.Errorf("answer: %v", err)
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

			got, err := c.RunnerEnded(t.Context(), "l1")
			if got != tc.want {
				t.Errorf("RunnerEnded = %q (%v), want %q", got, err, tc.want)
			}

			if (err != nil) != tc.fails {
				t.Errorf("error = %v, want one: %t", err, tc.fails)
			}

			if n := asked.Load(); n != tc.asked {
				t.Errorf("asked %d times, want %d", n, tc.asked)
			}
		})
	}
}
