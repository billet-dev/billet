package actions_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// THE STICKY DISK SENDS NO TOKEN THROUGH THE JOB'S PROXY (#2618), the metadata service's or its
// cache's, where Node's global agent follows it under NODE_USE_ENV_PROXY. That agent is made to
// connect to the proxy here, so a Node too old for the variable proves it as well, and the
// control request proves it does.
func TestTheStickyDiskSendsNoTokenThroughAProxy(t *testing.T) {
	t.Parallel()

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed on this build host")
	}

	var (
		mu    sync.Mutex
		asked []string
	)

	proxy := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		asked = append(asked, r.Host)
	}))
	defer proxy.Close()

	lib, err := filepath.Abs(filepath.Join("stickydisk", "lib.js"))
	if err != nil {
		t.Fatal(err)
	}

	// The two requests go first, and the process ends once the later control is answered.
	const script = `
const http = require("http");
const proxy = new URL(process.env.HTTP_PROXY);
http.globalAgent.createConnection = () => require("net").connect(proxy.port, proxy.hostname);
const lib = require(process.argv[1]);
lib.credentials().catch(() => {});
lib.cacheCall("http://192.0.2.2", "token", "/v1/volumes", {}).catch(() => {});
setTimeout(() => {
  const req = http.get("http://192.0.2.1/control", { timeout: 1000 }, () => process.exit(0));
  req.on("timeout", () => process.exit(0));
  req.on("error", () => process.exit(0));
}, 500);
`

	cmd := exec.CommandContext(t.Context(), node, "-e", script, lib)
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(strings.ToUpper(kv), "=")

		return strings.HasPrefix(name, "NODE_") || strings.HasPrefix(name, "BILLET_CACHE_") ||
			name == "HTTP_PROXY" || name == "NO_PROXY"
	}), "NODE_USE_ENV_PROXY=1", "HTTP_PROXY="+proxy.URL)

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}

	mu.Lock()
	defer mu.Unlock()

	if !slices.Equal(asked, []string{"192.0.2.1"}) {
		t.Errorf("the job's proxy was asked for %q, want the control request alone", asked)
	}
}
