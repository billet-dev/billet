package github

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// WHAT GITHUB SAYS OF AN INSTALLATION'S ALLOWANCE IS KEPT AS IT SAYS IT (#2099): its core allowance's
// remaining, limit and reset; never another resource's, and never an answer that says it incompletely
// or impossibly.
func TestAnAllowanceIsKeptAsGitHubSaysIt(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	reset := now.Add(40 * time.Minute)
	header := func(resource, remaining, limit, reset string) http.Header {
		h := http.Header{}
		for k, v := range map[string]string{"X-Ratelimit-Resource": resource, "X-Ratelimit-Remaining": remaining,
			"X-Ratelimit-Limit": limit, "X-Ratelimit-Reset": reset} {
			if v != "" {
				h.Set(k, v)
			}
		}

		return h
	}
	at := strconv.FormatInt(reset.Unix(), 10)

	var r allowanceRecord
	if _, ok := r.read(); ok {
		t.Fatal("an allowance was read before GitHub said one")
	}

	r.observe(header("core", "4200", "5000", at), now)
	if a, ok := r.read(); !ok || a.Remaining != 4200 || a.Limit != 5000 || !a.Reset.Equal(reset) || !a.At.Equal(now) {
		t.Errorf("the core allowance was kept as %+v (%v)", a, ok)
	}

	// NONE OF THESE REPLACES IT.
	for name, h := range map[string]http.Header{
		"another resource":       header("search", "1", "30", at),
		"no remaining":           header("core", "", "5000", at),
		"remaining past the cap": header("core", "6000", "5000", at),
		"a negative remaining":   header("core", "-1", "5000", at),
		"no reset":               header("core", "10", "5000", ""),
		"no headers":             nil,
	} {
		r.observe(h, now.Add(time.Minute))
		if a, _ := r.read(); a.Remaining != 4200 || !a.At.Equal(now) {
			t.Errorf("%s replaced the kept allowance: %+v", name, a)
		}
	}

	// AN ANSWER WITH NO RESOURCE NAMED is the core allowance's, as GitHub's REST answers say it.
	r.observe(header("", "3000", "5000", at), now.Add(time.Minute))
	if a, _ := r.read(); a.Remaining != 3000 {
		t.Errorf("an answer naming no resource was not kept: %+v", a)
	}
}

// THE WORKSPACES APP'S CLIENT KEEPS WHAT EVERY READ'S ANSWER SAYS of the installation's allowance.
func TestTheWorkspacesClientKeepsTheAllowanceItHears(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	reset := time.Now().Add(30 * time.Minute).Unix()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Ratelimit-Remaining", "1234")
		w.Header().Set("X-Ratelimit-Limit", "5000")
		w.Header().Set("X-Ratelimit-Reset", strconv.FormatInt(reset, 10))
		w.Header().Set("X-Ratelimit-Resource", "core")
		f.handler().ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	tokens := NewWorkspaceTokensAt(srv.URL, OrganizationTarget("acme"), 7, 42, testAppKey())
	if _, ok := tokens.Allowance(); ok {
		t.Fatal("an allowance was read before anything was asked")
	}
	if _, err := tokens.ResolveRepository(t.Context(), "acme/widgets"); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if a, ok := tokens.Allowance(); !ok || a.Remaining != 1234 || a.Limit != 5000 || a.Reset.Unix() != reset {
		t.Errorf("the client keeps %+v (%v), want what the read's answer said", a, ok)
	}
}
