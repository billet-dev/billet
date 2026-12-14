package github

import (
	"net/http"
	"strconv"
	"sync"
	"time"
)

// AN INSTALLATION'S HOURLY ALLOWANCE, AS GITHUB SAYS IT (#2099): every answer to a read carries the
// installation's remaining requests of its core allowance, its limit and when it resets, so the
// allowance is read from what GitHub said and never assumed. What the workspaces App's client last heard
// is kept, so a caller can hold back new work while what is open needs what is left.

// Allowance is what GitHub last said of an installation's core allowance: its remaining requests, its
// limit, when it resets, and when it was said.
type Allowance struct {
	Remaining int
	Limit     int
	Reset     time.Time
	At        time.Time
}

// allowanceRecord is the last Allowance a client heard, under its own lock.
type allowanceRecord struct {
	mu   sync.Mutex
	last Allowance
	ok   bool
}

// observe keeps what h says of the core allowance at now. An answer that names another resource (the
// search allowance), or says it incompletely, is not what the core allowance is, and is not kept.
func (r *allowanceRecord) observe(h http.Header, now time.Time) {
	if h == nil {
		return
	}
	if resource := h.Get("X-Ratelimit-Resource"); resource != "" && resource != "core" {
		return
	}

	remaining, err1 := strconv.Atoi(h.Get("X-Ratelimit-Remaining"))
	limit, err2 := strconv.Atoi(h.Get("X-Ratelimit-Limit"))
	reset, err3 := strconv.ParseInt(h.Get("X-Ratelimit-Reset"), 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || remaining < 0 || limit <= 0 || remaining > limit || reset <= 0 {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.last = Allowance{Remaining: remaining, Limit: limit, Reset: time.Unix(reset, 0), At: now}
	r.ok = true
}

// read is the last Allowance kept, and whether there is one.
func (r *allowanceRecord) read() (Allowance, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.last, r.ok
}

// Allowance is what GitHub last said of the workspaces App's installation's core allowance on an answer
// to one of this client's reads, and whether it has said anything yet.
func (w WorkspaceTokens) Allowance() (Allowance, bool) {
	if w.workspaceTokensState == nil || w.allowance == nil {
		return Allowance{}, false
	}

	return w.allowance.read()
}
