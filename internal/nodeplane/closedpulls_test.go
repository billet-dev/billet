package nodeplane_test

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/server"
)

// closedJIT is a tier's GitHub client that also lists a repository's closed pull requests.
type closedJIT struct {
	returnedJIT

	asked  atomic.Int32
	answer server.ClosedPullRequests
	err    error
}

func (j *closedJIT) ClosedPullRequestsSince(_ context.Context, owner, repository string, since time.Time,
	_ int, _ func() bool,
) (server.ClosedPullRequests, error) {
	j.asked.Add(1)

	// ASKED BY THE TIER'S SPELLING, whatever the node's.
	if owner != "acme" || repository != "api" || time.Since(since) < server.ClosedPullsWindow-time.Minute {
		return server.ClosedPullRequests{}, nil
	}

	return j.answer, j.err
}

// refScopedCatalog is one tier scoping acme/api's caches by pull request, one that proves nothing
// of acme/web's, and one that publishes acme/app's by proof, whose Actions caches are by ref.
func refScopedCatalog() []config.Tier {
	return []config.Tier{{
		Label: "billet-2vcpu", Provider: config.ProviderDocker, GuestOS: config.GuestLinux,
		VCPU: 2, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64", Trust: config.WorkloadUntrusted,
		CacheScope: &config.CacheScope{Owner: "acme", Repository: "api"},
		Cache:      &config.TierCache{Publish: config.CachePublishRefScoped},
	}, {
		Label: "billet-4vcpu", Provider: config.ProviderDocker, GuestOS: config.GuestLinux,
		VCPU: 4, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64", Trust: config.WorkloadUntrusted,
		CacheScope: &config.CacheScope{Owner: "acme", Repository: "web"},
		Cache:      &config.TierCache{Publish: config.CachePublishOff},
	}, {
		Label: "billet-8vcpu", Provider: config.ProviderDocker, GuestOS: config.GuestLinux,
		VCPU: 8, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64", Trust: config.WorkloadUntrusted,
		CacheScope: &config.CacheScope{Owner: "acme", Repository: "app"},
		Cache:      &config.TierCache{Publish: config.CachePublishDefaultBranch},
	}}
}

// A NODE IS TOLD WHICH OF A REF-SCOPED REPOSITORY'S PULL REQUESTS CLOSED, AND OF NO OTHER (#1733):
// across the authenticated wire, from the tier's GitHub client over the window the plane fixes,
// as GitHub listed them; a repository no tier scopes by pull request is refused without asking
// GitHub, and GitHub refusing the App the list is refused in its words.
func TestANodeIsToldWhichOfARefScopedRepositorysPullRequestsClosed(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)
	asOf := time.Unix(1796000000, 0).UTC()
	jit := &closedJIT{answer: server.ClosedPullRequests{Numbers: []int64{7, 9}, AsOf: asOf, Whole: true}}

	p := nodeplane.New(log, deployment, time.Minute, nodeplane.WithTierCatalog(refScopedCatalog()))
	srv := httptest.NewServer(nodeplane.Handler(log, p, &fakeStore{}, jit))
	t.Cleanup(srv.Close)

	c := dial(t, srv.URL)

	answer, err := c.ClosedPullRequests(t.Context(), "Acme", "API")
	if err != nil || !slices.Equal(answer.Numbers, []int64{7, 9}) || !answer.AsOf.Equal(asOf) || !answer.Whole {
		t.Fatalf("ClosedPullRequests = %+v, %v; want 7 and 9 as GitHub listed them", answer, err)
	}

	// NOT A NAME THAT FOLDS INTO IT BUT GITHUB'S: a Kelvin sign is no k.
	if _, err := c.ClosedPullRequests(t.Context(), "acme", "\u212api"); err == nil {
		t.Error("a name folding into the tier's only by Unicode was answered")
	}

	for _, repository := range []string{"web", "other"} {
		if _, err := c.ClosedPullRequests(t.Context(), "acme", repository); err == nil {
			t.Errorf("acme/%s, which no tier scopes by pull request, was answered", repository)
		}
	}

	if jit.asked.Load() != 1 {
		t.Errorf("GitHub was asked %d times, want once, for acme/api alone", jit.asked.Load())
	}

	if _, err := c.ClosedPullRequests(t.Context(), "acme", "app"); err != nil || jit.asked.Load() != 2 {
		t.Errorf("acme/app, whose tier keeps Actions caches by ref, = %v after %d reads, want answered", err,
			jit.asked.Load())
	}

	refused := &closedJIT{err: server.ErrPullRequestsRefused}
	p = nodeplane.New(log, deployment, time.Minute, nodeplane.WithTierCatalog(refScopedCatalog()))
	srv = httptest.NewServer(nodeplane.Handler(log, p, &fakeStore{}, refused))
	t.Cleanup(srv.Close)

	c = dial(t, srv.URL)

	if _, err := c.ClosedPullRequests(t.Context(), "Acme", "API"); err == nil ||
		!strings.Contains(err.Error(), "pull_requests: read") {
		t.Errorf("a list GitHub refused = %v, want refused in words naming the permission", err)
	}
}
