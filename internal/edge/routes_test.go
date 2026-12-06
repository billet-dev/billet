package edge

import (
	"bufio"
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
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

// servedRoutes is every route the edge may mount, from edgeRoutes whatever its options, and
// every route its API's document names: method and path, or a path alone for a route the edge
// mounts for every method. The API's mount itself is no route.
func servedRoutes(t *testing.T) []string {
	t.Helper()

	var out []string

	for _, rt := range edgeRoutes {
		switch rt.pattern {
		case "/api/v1/":
			continue
		case "GET /{$}":
			out = append(out, "GET /")
		default:
			out = append(out, rt.pattern)
		}
	}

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

	pathOf := func(route string) string {
		if _, path, ok := strings.Cut(route, " "); ok {
			return path
		}

		return route
	}

	for _, route := range served {
		found := slices.Contains(documented, route)
		if !strings.Contains(route, " ") {
			found = slices.ContainsFunc(documented, func(d string) bool { return pathOf(d) == route })
		}

		if !found {
			t.Errorf("the edge serves %s, which edge.md's route tables do not name", route)
		}
	}

	for _, route := range documented {
		found := slices.Contains(served, route) || slices.Contains(served, pathOf(route))
		if !found {
			t.Errorf("edge.md names %s, which the edge does not serve", route)
		}
	}
}
