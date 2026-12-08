package actions_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// THE STICKY DISK NAMES ITS RUN IN A HEADER, NEVER THE BODY (#1720): the node reads it to ask
// the plane about the job before it is bound, and a node that does not read it decodes the
// body strictly, so a field there would refuse every attach on an older node. Only a run
// GitHub's GITHUB_RUN_ID spells as a positive decimal is named; anything else names none.
func TestTheStickyDiskNamesItsRunInAHeader(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed on this build host")
	}

	var (
		mu     sync.Mutex
		named  []string
		bodies []string
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read the attach: %v", err)
		}

		mu.Lock()
		named = append(named, strings.Join(r.Header.Values("X-Billet-Run"), ","))
		bodies = append(bodies, string(body))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"slot":1,"device":"/dev/test","cold":true}`)); err != nil {
			t.Errorf("answer the attach: %v", err)
		}
	}))
	defer server.Close()

	lib, err := filepath.Abs(filepath.Join("stickydisk", "lib.js"))
	if err != nil {
		t.Fatalf("resolve lib.js: %v", err)
	}

	script := `
const lib = require(process.argv[1]);
lib.cacheCall(process.argv[2], "token", "/v1/volumes", { key: "k" }).then(
  () => console.log("ok"), (e) => { console.log("failed " + e.message); process.exit(1); });
`

	var base []string
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); name != "GITHUB_RUN_ID" && !strings.HasPrefix(name, "NODE_") {
			base = append(base, kv)
		}
	}

	for _, tc := range []struct{ run, want string }{
		{"31", "31"}, {"9007199254740991", "9007199254740991"}, {"", ""}, {"0", ""}, {"031", ""},
		{"abc", ""}, {"-1", ""}, {"99999999999999999", ""},
	} {
		mu.Lock()
		named, bodies = nil, nil
		mu.Unlock()

		cmd := exec.CommandContext(t.Context(), node, "-e", script, lib, server.URL)
		cmd.Env = append(append([]string{}, base...), "GITHUB_RUN_ID="+tc.run)

		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("GITHUB_RUN_ID=%q: node: %v\n%s", tc.run, err, out)
		}

		mu.Lock()
		if len(named) != 1 || named[0] != tc.want {
			t.Errorf("GITHUB_RUN_ID=%q named %q; want %q", tc.run, named, tc.want)
		}

		if len(bodies) != 1 || bodies[0] != `{"key":"k"}` {
			t.Errorf("GITHUB_RUN_ID=%q sent the body %q; want the call's own alone", tc.run, bodies)
		}
		mu.Unlock()
	}
}
