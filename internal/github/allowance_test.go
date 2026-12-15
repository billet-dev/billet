package github

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// countedFake is the workspaces fake answering every request made with an installation token as GitHub does
// (#2102): its core bucket stated, one fewer left for each, and nothing stated to a request signed with the
// App's JWT or answered 401 (measured 2026-12-15).
type countedFake struct {
	*workspacesFake
	mu        sync.Mutex
	remaining int64
	reset     time.Time
	// resource, when set, is the resource every statement names, none naming none.
	resource string
}

func (c *countedFake) server(t *testing.T) *httptest.Server {
	t.Helper()

	inner := c.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if isJWT(bearer) {
			// THE APP'S OWN ALLOWANCE, which GitHub did not state on 2026-12-15 and which is not the
			// installation's if it ever does: of the same hour and lower, so taking it would show.
			h := w.Header()
			h.Set("X-Ratelimit-Limit", "5000")
			h.Set("X-Ratelimit-Remaining", "1")
			h.Set("X-Ratelimit-Used", "4999")
			h.Set("X-Ratelimit-Reset", strconv.FormatInt(c.reset.Unix(), 10))
			h.Set("X-Ratelimit-Resource", "core")
		} else {
			c.mu.Lock()
			c.remaining--
			left := c.remaining
			c.mu.Unlock()

			h := w.Header()
			h.Set("X-Ratelimit-Limit", "5000")
			h.Set("X-Ratelimit-Remaining", strconv.FormatInt(left, 10))
			h.Set("X-Ratelimit-Used", strconv.FormatInt(5000-left, 10))
			h.Set("X-Ratelimit-Reset", strconv.FormatInt(c.reset.Unix(), 10))
			switch c.resource {
			case "":
				h.Set("X-Ratelimit-Resource", "core")
			case "none":
			default:
				h.Set("X-Ratelimit-Resource", c.resource)
			}
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	return srv
}

func newCountedFake(t *testing.T) *countedFake {
	t.Helper()

	return &countedFake{workspacesFake: newWorkspacesFake(t), remaining: 5000,
		reset: time.Now().Add(30 * time.Minute).Truncate(time.Second)}
}

// EVERY ANSWER OF THE INSTALLATION'S IS COUNTED INTO THE ONE RECORD, WHICHEVER CLIENT ASKED AND WHATEVER IT
// ASKED (#2102): a proof's reads and a workspace's mint through one App, and a second App of the same
// installation, as a key's rotation builds, counting into the same record; a request signed with the App's
// JWT states nothing and moves nothing.
func TestEveryAnswerOfTheInstallationIsCountedIntoOneRecord(t *testing.T) {
	t.Parallel()

	fake := newCountedFake(t)
	srv := fake.server(t)
	allowances := NewAllowances()
	if _, ok := allowances.Of(srv.URL, 42); ok {
		t.Fatal("an installation nothing asked about has an allowance")
	}

	first := NewWorkspaceTokensAt(srv.URL, OrganizationTarget("acme"), 7, 42, testAppKey()).CountedBy(allowances)
	req := WorkspaceRequest{Repository: "acme/widgets", RepositoryID: fakeRepoID, OrgID: fakeOrgID,
		UserID: fakeUserID}
	if _, err := first.ProveWriteAccess(t.Context(), req); err != nil {
		t.Fatalf("ProveWriteAccess: %v", err)
	}
	b, ok := allowances.Of(srv.URL, 42)
	if !ok || b.Remaining != 4997 || b.Limit != 5000 || !b.Reset.Equal(fake.reset) {
		t.Fatalf("after a proof the record says %+v (%t), want 4997 left of 5000 until %v", b, ok, fake.reset)
	}

	// A KEY'S ROTATION BUILDS THE APP AGAIN, and the record is the installation's, not the App's.
	rotated := NewWorkspaceTokensAt(srv.URL, OrganizationTarget("acme"), 7, 42, testAppKey()).CountedBy(allowances)
	tok, err := rotated.Mint(t.Context(), req)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if b, _ := allowances.Of(srv.URL, 42); b.Remaining != 4994 {
		t.Errorf("after the rotated App's proof the record says %d left, want 4994", b.Remaining)
	}
	if err := rotated.Revoke(t.Context(), tok); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if b, _ := allowances.Of(srv.URL, 42); b.Remaining != 4993 {
		t.Errorf("after the revocation the record says %d left, want 4993", b.Remaining)
	}

	// ANOTHER INSTALLATION IS ANOTHER RECORD.
	if _, ok := allowances.Of(srv.URL, 43); ok {
		t.Error("an installation nothing asked about took another's allowance")
	}
}

// WHAT IS NOT THE INSTALLATION'S BUCKET IS NOT RECORDED: an answer naming another resource, or none.
func TestAnotherResourcesAnswerIsNotRecorded(t *testing.T) {
	t.Parallel()

	for _, resource := range []string{"search", "none"} {
		fake := newCountedFake(t)
		fake.resource = resource
		srv := fake.server(t)
		allowances := NewAllowances()

		w := NewWorkspaceTokensAt(srv.URL, OrganizationTarget("acme"), 7, 42, testAppKey()).CountedBy(allowances)
		if _, err := w.ProveWriteAccess(t.Context(), WorkspaceRequest{Repository: "acme/widgets",
			RepositoryID: fakeRepoID, OrgID: fakeOrgID, UserID: fakeUserID}); err != nil {
			t.Fatalf("ProveWriteAccess: %v", err)
		}
		if b, ok := allowances.Of(srv.URL, 42); ok {
			t.Errorf("a statement naming resource %q was recorded: %+v", resource, b)
		}
	}
}

// A STATEMENT IS TAKEN ONLY WHERE IT IS ONE AND IS LATER (#2102, the REST budget's rules): a 401's never, an
// answer missing a header never, a reset past an hour and five minutes never, and within one hour, a reset
// stated a second apart included, never more left than was last stated.
func TestAnAllowanceIsTakenOnlyWhereItIsLater(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	reset := now.Add(40 * time.Minute)
	header := func(remaining int64, at time.Time) http.Header {
		h := http.Header{}
		h.Set("X-Ratelimit-Limit", "5000")
		h.Set("X-Ratelimit-Remaining", strconv.FormatInt(remaining, 10))
		h.Set("X-Ratelimit-Used", strconv.FormatInt(5000-remaining, 10))
		h.Set("X-Ratelimit-Reset", strconv.FormatInt(at.Unix(), 10))

		return h
	}
	a := NewAllowances()
	acc := a.account(apiBase, 1)

	acc.answered("", http.StatusOK, header(4000, reset), now)
	acc.answered("", http.StatusUnauthorized, header(10, reset), now)
	acc.answered("", http.StatusOK, header(4500, reset.Add(time.Second)), now)
	acc.answered("", http.StatusOK, http.Header{"X-Ratelimit-Remaining": {"1"}}, now)
	acc.answered("", http.StatusOK, header(3, now.Add(2*time.Hour)), now)
	if b, _ := a.Of("", 1); b.Remaining != 4000 {
		t.Fatalf("after a 401, a delayed answer a second's reset later, a partial one and a far reset the record "+
			"says %d left, want 4000", b.Remaining)
	}

	acc.answered("", http.StatusOK, header(3900, reset.Add(-time.Second)), now)
	if b, _ := a.Of("", 1); b.Remaining != 3900 || !b.Reset.Equal(reset.Add(time.Second)) {
		t.Errorf("a lower statement of the same hour, its reset a second earlier, left %d until %v, want 3900 "+
			"until the later reset stated, %v", b.Remaining, b.Reset, reset.Add(time.Second))
	}
	acc.answered("", http.StatusOK, header(4999, reset.Add(time.Hour)), now.Add(45*time.Minute))
	if b, _ := a.Of("", 1); b.Remaining != 4999 {
		t.Errorf("the next hour's statement was not taken: %d", b.Remaining)
	}
}

// ONE HOUR'S RESET STATED A SECOND APART IS ONE HOUR (measured 2026-12-15): only its remaining decides, and a
// reset past the jitter is another hour.
func TestARestBudgetsResetWithinAMinuteIsTheSameHour(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	old := RESTBudget{Remaining: 4997, Reset: at}

	if (RESTBudget{Remaining: 4999, Reset: at.Add(time.Second)}).Supersedes(old) {
		t.Error("a statement a second's reset later with more left superseded")
	}
	if !(RESTBudget{Remaining: 4990, Reset: at.Add(-time.Second)}).Supersedes(old) {
		t.Error("a statement a second's reset earlier with less left did not supersede")
	}
	if !(RESTBudget{Remaining: 5000, Reset: at.Add(time.Hour)}).Supersedes(old) {
		t.Error("the next hour's statement did not supersede")
	}
	if (RESTBudget{Remaining: 1, Reset: at.Add(-time.Hour)}).Supersedes(old) {
		t.Error("an hour that ended superseded the current one")
	}

	// A MERGE IS AS NEW AS THE NEWER READ, whichever statement it keeps, and keeps the hour's latest reset.
	read := at.Add(-30 * time.Minute)
	newer := RESTBudget{Remaining: 4997, Reset: at, Read: read.Add(time.Second)}
	older := RESTBudget{Remaining: 4997, Reset: at, Read: read}
	for _, m := range []RESTBudget{newer.Merged(older), older.Merged(newer)} {
		if !m.Read.Equal(read.Add(time.Second)) {
			t.Errorf("a merge of two reads is as new as %v, want the newer %v", m.Read, read.Add(time.Second))
		}
	}
	lower := RESTBudget{Remaining: 4000, Reset: at.Add(-time.Second), Read: read}
	if m := lower.Merged(old); m.Remaining != 4000 || !m.Reset.Equal(at) {
		t.Errorf("a lower statement an earlier second merged as %d until %v, want 4000 until %v", m.Remaining,
			m.Reset, at)
	}
}
