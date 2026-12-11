package nodeclient_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeclient"
)

// A PLANE BELOW VersionClosedPullRequests IS NEVER ASKED WHICH PULL REQUESTS CLOSED (#1733): it has
// no such route, so the node retires nothing; a plane at it is asked, by the repository.
func TestOnlyAPlaneThatKnowsIsAskedWhichPullRequestsClosed(t *testing.T) {
	t.Parallel()

	for _, version := range []int{nodeapi.VersionClosedPullRequests - 1, nodeapi.VersionClosedPullRequests} {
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

			q := r.URL.Query()
			if r.URL.Path != "/v1/nodes/n1/closed-pull-requests" ||
				q.Get(nodeapi.ClosedPullRequestsOwnerParam) != "acme" || q.Get(nodeapi.ClosedPullRequestsRepositoryParam) != "api" {
				t.Errorf("asked %s", r.URL)
			}

			if err := json.NewEncoder(w).Encode(nodeapi.ClosedPullRequestsResponse{
				Numbers: []int64{7}, AsOf: time.Unix(1796000000, 0).UTC(), Whole: true,
			}); err != nil {
				t.Errorf("answer the question: %v", err)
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

		answer, err := c.ClosedPullRequests(t.Context(), "acme", "api")

		if version < nodeapi.VersionClosedPullRequests {
			if !errors.Is(err, nodeclient.ErrPlaneTooOld) || asked.Load() != 0 {
				t.Errorf("v%d: %v after %d asks; want ErrPlaneTooOld and nothing asked", version, err, asked.Load())
			}

			continue
		}

		if err != nil || len(answer.Numbers) != 1 || answer.Numbers[0] != 7 || !answer.Whole || asked.Load() != 1 {
			t.Errorf("v%d: %+v, %v after %d asks; want pull request 7, whole, asked once", version, answer, err,
				asked.Load())
		}
	}
}
