package cache

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/cli"
)

// THE GO HELPER'S RUN IS GITHUB_RUN_ID AS THE NODE READS ITS HEADER (#1720): a positive
// decimal of at most 16 digits, or none.
func TestTheGoHelpersRunIsAPositiveDecimalOrNone(t *testing.T) {
	t.Parallel()

	for value, want := range map[string]int64{
		"31": 31, "9007199254740991": 9007199254740991, "": 0, "0": 0, "031": 0, "-1": 0, "+1": 0,
		"3 1": 0, "abc": 0, "12345678901234567": 0,
	} {
		if got := runID(value); got != want {
			t.Errorf("runID(%q) = %d; want %d", value, got, want)
		}
	}
}

// THE GUEST'S GOCACHEPROG NAMES THE RUN ITS ENVIRONMENT SAYS (#1720), through the command a
// guest image runs, so the node can ask about the job before it is bound.
func TestTheGuestsGoHelperNamesItsRun(t *testing.T) {
	t.Parallel()

	var (
		mu    sync.Mutex
		named []string
	)

	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		named = append(named, strings.Join(r.Header.Values("X-Billet-Run"), ","))
		mu.Unlock()
		http.NotFound(w, r)
	}))
	t.Cleanup(node.Close)

	environment := map[string]string{
		"GITHUB_RUN_ID": "31", envCacheEndpoint: node.URL, envCacheToken: "token", envGoCacheDir: t.TempDir(),
	}

	in := strings.NewReader(`{"ID":1,"Command":"get","ActionID":"AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE="}` + "\n" +
		`{"ID":2,"Command":"close"}` + "\n")

	var out bytes.Buffer

	err := cmdCacheGoCacheProg(t.Context(), cli.Env{
		Stdin: in, Stdout: &out, Stderr: &out, Getenv: func(name string) string { return environment[name] },
	}, nil)
	if err != nil {
		t.Fatalf("gocacheprog: %v\n%s", err, out.String())
	}

	mu.Lock()
	defer mu.Unlock()

	if len(named) == 0 || slices.ContainsFunc(named, func(n string) bool { return n != "31" }) {
		t.Fatalf("the helper named runs %q; want 31 on every request", named)
	}
}
