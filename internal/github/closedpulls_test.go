package github

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// closedPullsServer answers the closed list from pages, a page of JSON for each page asked,
// and status for every page when it is not 200.
func closedPullsServer(t *testing.T, status int, pages ...string) (*runnerGroupPolicyClient, *atomic.Int32) {
	t.Helper()

	key, _ := testKeyPKCS1(t)

	var asked atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/installations/22/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":"installation-secret","expires_at":%q}`,
			time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	})
	mux.HandleFunc("GET /repos/acme/api/pulls", func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)

		q := r.URL.Query()
		if q.Get("state") != "closed" || q.Get("sort") != "updated" || q.Get("direction") != "desc" {
			t.Errorf("the list was asked as %s, want closed, by update, newest first", r.URL.RawQuery)
		}

		if status != http.StatusOK {
			w.WriteHeader(status)
			fmt.Fprint(w, `{"message":"Resource not accessible by integration"}`)

			return
		}

		var page int
		if _, err := fmt.Sscan(q.Get("page"), &page); err != nil || page < 1 || page > len(pages) {
			fmt.Fprint(w, `[]`)

			return
		}

		fmt.Fprint(w, pages[page-1])
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return newRunnerGroupPolicyClient(defaultPolicyBounds, srv.URL, OrganizationTarget("acme"), 11, 22, key), &asked
}

// pullsPage is a page of n closed pull requests numbered down from first, each updated an hour
// before the last, the first at newest.
func pullsPage(first int64, n int, newest time.Time) string {
	items := make([]string, 0, n)
	for i := range n {
		items = append(items, fmt.Sprintf(`{"number":%d,"state":"closed","updated_at":%q,"head":{"repo":{}}}`,
			first-int64(i), newest.Add(-time.Duration(i)*time.Hour).UTC().Format(time.RFC3339)))
	}

	return "[" + strings.Join(items, ",") + "]"
}

// A REPOSITORY'S CLOSED PULL REQUESTS ARE LISTED NEWEST UPDATE FIRST, UNTIL ONE OLDER THAN THE
// BOUND (#1733): whole once an update past it or a short page is reached, and cut, not whole, at
// the pages asked or where its caller says to stop; never past what was asked.
func TestClosedPullRequestsAreListedUntilTheBound(t *testing.T) {
	t.Parallel()

	now := time.Now().Truncate(time.Second)
	full := pullsPage(500, closedPullsPerPage, now)
	second := pullsPage(500-closedPullsPerPage, closedPullsPerPage, now.Add(-closedPullsPerPage*time.Hour))

	c, asked := closedPullsServer(t, http.StatusOK, full, second)

	// THE BOUND IN THE SECOND PAGE, between its sixth and seventh: whole, and nothing older.
	since := now.Add(-(closedPullsPerPage + 5) * time.Hour).Add(-time.Minute)

	got, err := c.ClosedPullRequestsSince(t.Context(), "acme", "api", since, 5, nil)
	if err != nil {
		t.Fatalf("ClosedPullRequestsSince: %v", err)
	}

	if !got.Whole || len(got.Numbers) != closedPullsPerPage+6 || got.Numbers[0] != 500 ||
		slices.Contains(got.Numbers, int64(500-closedPullsPerPage-6)) || asked.Load() != 2 {
		t.Fatalf("listed %d (whole %v) in %d pages, want %d whole in two", len(got.Numbers), got.Whole,
			asked.Load(), closedPullsPerPage+6)
	}

	if got.AsOf.Before(now) {
		t.Errorf("as of %v, before it was asked at %v", got.AsOf, now)
	}

	// CUT AT ITS PAGES: still closed, not whole.
	c, _ = closedPullsServer(t, http.StatusOK, full, second)

	cut, err := c.ClosedPullRequestsSince(t.Context(), "acme", "api", now.Add(-1000*time.Hour), 1, nil)
	if err != nil || cut.Whole || len(cut.Numbers) != closedPullsPerPage {
		t.Errorf("a list cut at one page = %d (whole %v), %v; want a page, not whole", len(cut.Numbers), cut.Whole, err)
	}

	// STOPPED BY ITS CALLER before the second page.
	c, asked = closedPullsServer(t, http.StatusOK, full, second)
	calls := 0

	stopped, err := c.ClosedPullRequestsSince(t.Context(), "acme", "api", now.Add(-1000*time.Hour), 5,
		func() bool { calls++; return calls == 1 })
	if err != nil || stopped.Whole || asked.Load() != 1 {
		t.Errorf("a list its caller stopped asked %d pages (whole %v), %v; want one, not whole", asked.Load(),
			stopped.Whole, err)
	}

	// A SHORT PAGE IS THE END.
	c, _ = closedPullsServer(t, http.StatusOK, pullsPage(9, 3, now))

	short, err := c.ClosedPullRequestsSince(t.Context(), "acme", "api", now.Add(-1000*time.Hour), 5, nil)
	if err != nil || !short.Whole || !slices.Equal(short.Numbers, []int64{9, 8, 7}) {
		t.Errorf("a short list = %v (whole %v), %v; want 9, 8, 7, whole", short.Numbers, short.Whole, err)
	}
}

// AN INSTALLATION REFUSED THE LIST IS ErrPullRequestsUnreadable (#1733): an App without
// pull_requests: read, which retires nothing; a pull request listed without its state, or not
// closed, refuses the whole answer.
func TestAClosedListGitHubRefusesOrGarblesRetiresNothing(t *testing.T) {
	t.Parallel()

	c, _ := closedPullsServer(t, http.StatusForbidden)

	_, err := c.ClosedPullRequestsSince(t.Context(), "acme", "api", time.Now().Add(-time.Hour), 3, nil)
	if !errors.Is(err, ErrPullRequestsUnreadable) {
		t.Errorf("a 403 = %v, want ErrPullRequestsUnreadable", err)
	}

	for name, page := range map[string]string{
		"open":       `[{"number":4,"state":"open","updated_at":"2026-12-11T00:00:00Z"}]`,
		"no state":   `[{"number":4,"updated_at":"2026-12-11T00:00:00Z"}]`,
		"no number":  `[{"state":"closed","updated_at":"2026-12-11T00:00:00Z"}]`,
		"no updated": `[{"number":4,"state":"closed"}]`,
	} {
		c, _ := closedPullsServer(t, http.StatusOK, page)
		if got, err := c.ClosedPullRequestsSince(t.Context(), "acme", "api", time.Time{}, 3, nil); err == nil {
			t.Errorf("%s: listed %v, want the answer refused", name, got.Numbers)
		}
	}
}

// A 403 THAT IS A RATE LIMIT IS NO REFUSAL (#1733): GitHub's secondary limit answers 403, and an
// installation it throttles is throttled, never taken to lack pull_requests: read.
func TestARateLimited403IsNoRefusal(t *testing.T) {
	t.Parallel()

	key, _ := testKeyPKCS1(t)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/installations/22/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":"installation-secret","expires_at":%q}`,
			time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	})
	mux.HandleFunc("GET /repos/acme/api/pulls", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"You have exceeded a secondary rate limit."}`)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := newRunnerGroupPolicyClient(defaultPolicyBounds, srv.URL, OrganizationTarget("acme"), 11, 22, key)

	_, err := c.ClosedPullRequestsSince(t.Context(), "acme", "api", time.Now().Add(-time.Hour), 3, nil)

	api, ok := errors.AsType[*APIError](err)
	if errors.Is(err, ErrPullRequestsUnreadable) || !ok || !api.RateLimited {
		t.Errorf("a rate-limited 403 = %v, want a rate limit and no refusal", err)
	}
}
