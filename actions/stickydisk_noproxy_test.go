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

// THE STICKY DISK ASKS THE METADATA SERVICE PAST THE JOB'S PROXY (#2618), where Node's global
// agent would follow it under NODE_USE_ENV_PROXY. The control request, by that agent, proves
// this Node does; one too old to skips.
func TestTheStickyDiskAsksTheMetadataServiceWithNoProxy(t *testing.T) {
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

	// The metadata request goes first, and the process ends once the later control is answered.
	const script = `
require(process.argv[1]).credentials().catch(() => {});
setTimeout(() => {
  const req = require("http").get("http://192.0.2.1/control", { timeout: 1000 }, () => process.exit(0));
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

	if slices.ContainsFunc(asked, func(h string) bool { return strings.HasPrefix(h, "169.254.") }) {
		t.Errorf("the job's proxy was asked for the metadata service: %q", asked)
	}

	if !slices.Contains(asked, "192.0.2.1") {
		t.Skipf("this Node follows no proxy from its environment (asked: %q)", asked)
	}
}
