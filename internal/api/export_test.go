package api

import (
	"net/http"

	"github.com/junioryono/billet/internal/webauth"
)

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
