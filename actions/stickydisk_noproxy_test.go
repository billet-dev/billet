package actions_test

import (
	"io"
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
		mu     sync.Mutex
		asked  []string
		direct []string
	)

	// WHAT ANSWERS EVERY REQUEST THAT TAKES NO PROXY, the metadata service and the cache both.
	there := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		direct = append(direct, r.Method+" "+r.Host+r.URL.Path+" "+r.Header.Get("X-Metadata-Token")+
			r.Header.Get("Authorization"))

		answer := map[string]string{
			"/latest/api/token":                       "session",
			"/latest/meta-data/billet/cache-endpoint": "http://192.0.2.2",
			"/latest/meta-data/billet/cache-token":    "bearer",
			"/v1/volumes":                             "{}",
		}[r.URL.Path]
		if _, err := io.WriteString(w, answer); err != nil {
			t.Errorf("answer %s: %v", r.URL.Path, err)
		}
	}))
	defer there.Close()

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

	// EVERY OTHER AGENT CONNECTS TO WHAT ANSWERS THERE, so both operations finish as they do in a
	// guest, and the control goes last by the global agent.
	const script = `
const http = require("http");
const net = require("net");
const to = (url) => () => net.connect(new URL(url).port, new URL(url).hostname);
http.Agent.prototype.createConnection = to(process.env.THERE);
http.globalAgent.createConnection = to(process.env.HTTP_PROXY);
const lib = require(process.argv[1]);
(async () => {
  const { endpoint, token } = await lib.credentials();
  await lib.cacheCall(endpoint, token, "/v1/volumes", {});
  await new Promise((resolve, reject) => {
    http.get("http://192.0.2.1/control", (res) => { res.resume(); res.on("end", resolve); }).on("error", reject);
  });
})().catch((err) => { console.error(err); process.exit(1); });
`

	cmd := exec.CommandContext(t.Context(), node, "-e", script, lib)
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(strings.ToUpper(kv), "=")

		return strings.HasPrefix(name, "NODE_") || strings.HasPrefix(name, "BILLET_CACHE_") ||
			name == "HTTP_PROXY" || name == "NO_PROXY" || name == "GITHUB_RUN_ID"
	}), "NODE_USE_ENV_PROXY=1", "HTTP_PROXY="+proxy.URL, "THERE="+there.URL)

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}

	mu.Lock()
	defer mu.Unlock()

	if !slices.Equal(asked, []string{"192.0.2.1"}) {
		t.Errorf("the job's proxy was asked for %q, want the control request alone", asked)
	}

	if want := []string{
		"PUT 169.254.169.254/latest/api/token ",
		"GET 169.254.169.254/latest/meta-data/billet/cache-endpoint session",
		"GET 169.254.169.254/latest/meta-data/billet/cache-token session",
		"POST 192.0.2.2/v1/volumes Bearer bearer",
	}; !slices.Equal(direct, want) {
		t.Errorf("asked with no proxy: %q, want %q", direct, want)
	}
}
