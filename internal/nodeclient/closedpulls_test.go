package nodeclient_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeclient"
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

// THE PLANE'S READ OF GITHUB'S LIST OUTLASTS AN ORDINARY REQUEST'S BOUND, AND IS WAITED FOR (#1733):
// a busy repository's list is a dozen pages, and a node that gave up at the ordinary bound would
// ask again only hours later, of a plane that had forgotten the answer.
func TestTheClosedListIsWaitedForPastAnOrdinaryRequest(t *testing.T) {
	t.Parallel()

	const bound = 200 * time.Millisecond

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		var answer any = nodeapi.RegisterResponse{Version: nodeapi.VersionClosedPullRequests, LeaseTTLSeconds: 60,
			PollSeconds: 30}
		if r.URL.Path != "/v1/register" {
			time.Sleep(3 * bound)

			answer = nodeapi.ClosedPullRequestsResponse{Numbers: []int64{7}, Whole: true}
		}

		if err := json.NewEncoder(w).Encode(answer); err != nil {
			t.Errorf("answer %s: %v", r.URL, err)
		}
	}))
	t.Cleanup(srv.Close)

	c, err := nodeclient.New(nodeclient.Options{Base: srv.URL, Node: "n1", RequestTimeout: bound})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	for deadline := time.Now().Add(30 * time.Second); ; {
		// A SLOW MACHINE'S REGISTRATION may itself pass the short bound.
		if err = c.Register(t.Context(), testRegistration()); err == nil || time.Now().After(deadline) {
			break
		}
	}

	if err != nil {
		t.Fatalf("register: %v", err)
	}

	if answer, err := c.ClosedPullRequests(t.Context(), "acme", "api"); err != nil || len(answer.Numbers) != 1 {
		t.Errorf("a list answered after an ordinary request's bound = %+v, %v; want it", answer, err)
	}
}
