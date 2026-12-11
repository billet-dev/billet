package api_test

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/api"
)

// THE API'S DOCUMENT NAMES EVERY ROUTE IT SERVES, AND NOTHING ELSE (#1580): the edge's route
// table is held to the document, so a route the document left out would be one an operator
// could not read of either.
func TestTheDocumentNamesEveryRouteTheAPIServes(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)

	a, err := api.New(&fakeJobs{}, backend(), nil, &fakeApplications{}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	served := api.RoutesOf(a)
	if len(served) == 0 {
		t.Fatal("the API mounted no route")
	}

	raw, err := os.ReadFile("openapi.json")
	if err != nil {
		t.Fatal(err)
	}

	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}

	var documented []string

	for path, ops := range doc.Paths {
		for method := range ops {
			switch method {
			case "get", "post", "put", "patch", "delete":
				documented = append(documented, strings.ToUpper(method)+" "+path)
			}
		}
	}

	slices.Sort(served)
	slices.Sort(documented)

	if !slices.Equal(served, documented) {
		t.Errorf("the API serves\n%s\nand its document names\n%s", strings.Join(served, "\n"),
			strings.Join(documented, "\n"))
	}
}
