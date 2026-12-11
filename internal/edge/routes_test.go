package edge

import (
	"bufio"
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	webapp "github.com/billet-dev/billet/app"
)

// routeSpan is one route as edge.md's tables name it: a method and a path, `<name>` for a
// path's variable part.
var routeSpan = regexp.MustCompile("`((?:GET|POST|PUT|PATCH|DELETE) /[^` ]*)`")

// documentedRoutes is every route edge.md's route tables name, method and path, each variable
// written as the mux writes it ({name}).
func documentedRoutes(t *testing.T) []string {
	t.Helper()

	f, err := os.Open("../../docs/operating/edge.md")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var (
		out     []string
		inTable bool
	)

	variable := regexp.MustCompile(`<([a-z_]+)>`)
	lines := bufio.NewScanner(f)
	lines.Buffer(make([]byte, 1<<20), 1<<20)

	for lines.Scan() {
		line := lines.Text()

		switch {
		case line == "| Route | Who | What |":
			inTable = true

			continue
		case !strings.HasPrefix(line, "|"):
			inTable = false

			continue
		case !inTable || strings.HasPrefix(line, "|---"):
			continue
		}

		// THE ROUTE CELL ALONE: what a row's other cells name is prose.
		cell, _, _ := strings.Cut(strings.TrimPrefix(line, "|"), " | ")
		for _, m := range routeSpan.FindAllStringSubmatch(cell, -1) {
			out = append(out, variable.ReplaceAllString(m[1], "{$1}"))
		}
	}

	if err := lines.Err(); err != nil {
		t.Fatal(err)
	}

	return out
}

// methodless is the method a client uses on each route the edge mounts for every method, which
// the route tables name it by.
var methodless = map[string][]string{
	"/api/v1/workspaces/{id}/attach":               {"GET"},
	"/api/v1/jobs/{lease}/attach":                  {"GET"},
	"/api/v1/browser/sessions/{id}/cdp":            {"GET"},
	"/api/v1/browser/sessions/{id}/view":           {"GET"},
	"/.well-known/oauth-authorization-server":      {"GET"},
	"/.well-known/oauth-protected-resource/api/v1": {"GET"},
	"/.well-known/oauth-protected-resource/mcp":    {"GET"},
	"/oauth/register":                              {"POST"},
	"/oauth/token":                                 {"POST"},
	"/oauth/revoke":                                {"POST"},
	"/mcp":                                         {"POST"},
}

// apiRoutes is every route the API's committed document names, method and path.
func apiRoutes(t *testing.T) []string {
	t.Helper()

	raw, err := os.ReadFile("../api/openapi.json")
	if err != nil {
		t.Fatal(err)
	}

	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}

	var out []string

	for path, ops := range doc.Paths {
		for method := range ops {
			switch method {
			case "get", "post", "put", "patch", "delete":
				out = append(out, strings.ToUpper(method)+" "+path)
			}
		}
	}

	return out
}

// servedRoutes is every route the edge may mount, from edgeRoutes whatever its options (a
// route mounted for every method named with its client's), and every route the API's document
// names. The API's mount itself is no route; the test proves it serves the document's.
func servedRoutes(t *testing.T) []string {
	t.Helper()

	var out []string

	for _, rt := range edgeRoutes {
		switch {
		case rt.pattern == "/api/v1/":
			continue
		case rt.pattern == "GET /{$}":
			out = append(out, "GET /")
		case !strings.Contains(rt.pattern, " "):
			methods, ok := methodless[rt.pattern]
			if !ok {
				t.Errorf("%s is mounted for every method and names none its client uses: add it to methodless",
					rt.pattern)
			}

			for _, m := range methods {
				out = append(out, m+" "+rt.pattern)
			}
		default:
			// A PATH'S REST ({path...}) IS NAMED AS ANY OTHER VARIABLE: <path>.
			out = append(out, strings.ReplaceAll(rt.pattern, "...}", "}"))
		}
	}

	// THE APP'S CLIENT ROUTES (#519), its router's, but the origin, which edgeRoutes names: a
	// screen added to the app is a route the table must name.
	routes, err := webapp.Routes()
	if err != nil {
		t.Fatal(err)
	}

	for _, rt := range routes {
		if rt != "/" {
			out = append(out, "GET "+rt)
		}
	}

	return append(out, apiRoutes(t)...)
}

// THE OPERATOR'S ROUTE TABLE NAMES EVERY ROUTE THE EDGE SERVES, AND NOTHING IT DOES NOT (#1580):
// it once listed the session and the jobs while the edge served forty routes more. A route the
// edge mounts for every method is named with the method its client uses.
func TestTheRouteTableNamesEveryRouteTheEdgeServes(t *testing.T) {
	t.Parallel()

	documented := documentedRoutes(t)
	served := servedRoutes(t)

	if len(documented) == 0 || len(served) == 0 {
		t.Fatalf("%d routes documented and %d served: the test reads nothing", len(documented), len(served))
	}

	slices.Sort(documented)
	slices.Sort(served)

	// ONE ROUTE, ONE MOUNT: an edge route that shadowed one the API's document names would be
	// held twice here and pass the comparison below.
	for i := 1; i < len(served); i++ {
		if served[i] == served[i-1] {
			t.Errorf("%s is served twice: by the edge and by the API's document", served[i])
		}
	}

	// NO API PATH SHADOWED BY A ROUTE THE EDGE MOUNTS FOR EVERY METHOD, whatever the method the
	// document names: such a route takes the path's every request ahead of the API.
	wildcard := regexp.MustCompile(`\{[^}]+\}`)

	for pattern := range methodless {
		for _, api := range apiRoutes(t) {
			// COMPARED AS THE MUX MATCHES THEM, whatever each names its variables.
			if _, path, _ := strings.Cut(api, " "); wildcard.ReplaceAllString(path, "{}") ==
				wildcard.ReplaceAllString(pattern, "{}") {
				t.Errorf("the edge mounts %s for every method, which shadows the API's %s", pattern, api)
			}
		}
	}

	// NO STALE METHOD: every route methodless names is one the edge mounts for every method.
	for pattern := range methodless {
		if !slices.ContainsFunc(edgeRoutes, func(rt route) bool { return rt.pattern == pattern }) {
			t.Errorf("methodless names %s, which the edge does not mount", pattern)
		}
	}

	for _, route := range served {
		if !slices.Contains(documented, route) {
			t.Errorf("the edge serves %s, which edge.md's route tables do not name", route)
		}
	}

	for _, route := range documented {
		if !slices.Contains(served, route) {
			t.Errorf("edge.md names %s, which the edge does not serve", route)
		}
	}
}

// THE API'S DOCUMENT IS SERVED BEHIND THE EDGE'S AUTHENTICATION (#1580): asked with no
// credential, every route it names meets the mount's authentication, never a 404. That proves
// the mount; internal/api's TestTheDocumentNamesEveryRouteTheAPIServes holds the document to the
// API's own routes, which that mount serves.
func TestTheEdgeServesEveryRouteTheAPIsDocumentNames(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	variable := regexp.MustCompile(`\{[a-z_]+\}`)

	for _, route := range apiRoutes(t) {
		method, path, _ := strings.Cut(route, " ")

		rec := r.do(method, variable.ReplaceAllString(path, "x"), func(req *http.Request) {
			req.Header.Set("Origin", origin)
		})
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s with no credential: %d, want the API's 401", route, rec.Code)
		}
	}
}
