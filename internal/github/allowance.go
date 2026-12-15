package github

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

// AN INSTALLATION'S ALLOWANCE, AS EVERY CLIENT OF IT HAS SEEN GITHUB STATE IT (#2102). Every request made
// with one of an installation's tokens draws on one hourly bucket, a scoped token's as much as the
// installation's own: three reads through two tokens counted 4999, 4998 and 4997 (measured 2026-12-15 on
// the workspaces App's installation). A request signed with the App's JWT (a token's mint, /app) and an
// answer of 401 state no bucket at all, a revocation and /rate_limit state it and cost nothing, and every
// answer that states it names the resource core.

// Allowances is each installation's allowance as the last answer to any of its clients stated it, shared
// by every client built with it, so one process holds one record an installation whatever asks GitHub
// and whichever key it signs with.
type Allowances struct {
	mu sync.Mutex
	by map[allowanceKey]*restAccount
}

// allowanceKey is an installation of the REST API at base.
type allowanceKey struct {
	base         string
	installation int64
}

// NewAllowances is a record of no installation's allowance yet.
func NewAllowances() *Allowances {
	return &Allowances{by: map[allowanceKey]*restAccount{}}
}

// account is the installation's record, made the first time it is asked for.
func (a *Allowances) account(base string, installation int64) *restAccount {
	a.mu.Lock()
	defer a.mu.Unlock()

	k := allowanceKey{base: base, installation: installation}
	acc, ok := a.by[k]
	if !ok {
		acc = &restAccount{}
		a.by[k] = acc
	}

	return acc
}

// Of is the installation's allowance at base (empty is the real GitHub) as GitHub last stated it, false
// before any answer to one of its clients stated one.
func (a *Allowances) Of(base string, installation int64) (RESTBudget, bool) {
	if base == "" {
		base = apiBase
	}

	acc := a.account(base, installation)
	acc.mu.Lock()
	defer acc.mu.Unlock()

	return acc.budget, acc.stated
}

// Each is every installation's allowance some answer stated, by its id, for a scrape.
func (a *Allowances) Each(visit func(installation int64, b RESTBudget)) {
	a.mu.Lock()
	accounts := make(map[allowanceKey]*restAccount, len(a.by))
	for k, acc := range a.by {
		accounts[k] = acc
	}
	a.mu.Unlock()

	for k, acc := range accounts {
		acc.mu.Lock()
		b, ok := acc.budget, acc.stated
		acc.mu.Unlock()

		if ok {
			visit(k.installation, b)
		}
	}
}

// allowanceTransport records what every answer through it states of its installation's allowance.
type allowanceTransport struct {
	next    http.RoundTripper
	account *restAccount
	now     func() time.Time
}

// RoundTrip records the answer's statement, if it makes one of the core bucket: never to a request signed
// with the App's JWT, which draws on the App's own allowance whatever its answer says, a 401's never
// (restAccount.answered), and an answer naming another resource, or none, is not the installation's.
func (t allowanceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	bearer, _ := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	byApp := isJWT(bearer)

	resp, err := t.next.RoundTrip(req)
	if err != nil || byApp {
		return resp, err
	}

	// EVERY STATEMENT OF THE BUCKET NAMED core (measured 2026-12-15), so one that names none is no one's.
	if resp.Header.Get("X-Ratelimit-Resource") == "core" {
		t.account.answered("", resp.StatusCode, resp.Header, t.now())
	}

	return resp, nil
}

// CountedBy is w recording every answer of its installation's into allowances: every request it makes
// through its one client, the proof's reads, a scoped token's reads, its revocation and the mint alike. It
// sets that client's transport in place, which every copy of w and its proof's token source share, so it
// is asked once, where w is made.
func (w WorkspaceTokens) CountedBy(allowances *Allowances) WorkspaceTokens {
	// ONLY BILLET'S OWN BOUNDED TRANSPORT IS WRAPPED, which every workspaces client is made with: a client
	// without one would reach the process-wide default, which nothing here may.
	if w.workspaceTokensState == nil || allowances == nil || w.client.Transport == nil {
		return w
	}

	w.client.Transport = allowanceTransport{next: w.client.Transport,
		account: allowances.account(w.base, w.installationID), now: time.Now}

	return w
}
