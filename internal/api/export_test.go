package api

import (
	"net/http"

	"github.com/junioryono/billet/internal/webauth"
)

// HeldStats is how many windows' reads the statistics hold.
func HeldStats(a *API) int {
	a.stats.mu.Lock()
	defer a.stats.mu.Unlock()

	return len(a.stats.held)
}

// HoldStatsComputing takes every place the statistics count in, until release is called.
func HoldStatsComputing(a *API) (release func()) {
	for range cap(a.stats.computing) {
		a.stats.computing <- struct{}{}
	}

	return func() {
		for range cap(a.stats.computing) {
			<-a.stats.computing
		}
	}
}

// HoldCountsComputing takes every place the counts count in, until release is called.
func HoldCountsComputing(a *API) (release func()) {
	for range cap(a.counts.computing) {
		a.counts.computing <- struct{}{}
	}

	return func() {
		for range cap(a.counts.computing) {
			<-a.counts.computing
		}
	}
}

// GranteeResponse is granteeResponse, for the external tests that place every answer field.
var GranteeResponse = granteeResponse

// RoutesOf is every route pattern a serves, as its routes mounts them, in order.
func RoutesOf(a *API) []string {
	var out []string

	a.routes(&webauth.Grant{}, func(pattern string, _ func(http.ResponseWriter, *http.Request)) {
		out = append(out, pattern)
	})

	return out
}
