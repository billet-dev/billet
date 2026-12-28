package gocacheprog

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/httptransport"
)

const (
	noProxyChild = "BILLET_TEST_GOCACHEPROG_NO_PROXY_CHILD"
	noProxyNode  = "BILLET_TEST_GOCACHEPROG_NO_PROXY_NODE"
)

// THE NODE IS NEVER ASKED THROUGH THE JOB'S PROXY (#2686), which would read the job's cache
// token. In a process of its own, since net/http reads the proxy's environment once; and
// the control request proves that process does proxy.
func TestTheNodeIsNeverAskedThroughAProxy(t *testing.T) {
	// TEST-NET-1: nothing answers there, and unlike loopback net/http proxies it.
	const nowhere = "192.0.2.1:80"

	if os.Getenv(noProxyChild) != "" {
		nodeTransport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			// ONLY THE NODE'S OWN ADDRESS: a dial of the proxy has to reach the proxy.
			if addr == nowhere {
				addr = os.Getenv(noProxyNode)
			}

			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}

		exchange(t, Config{Dir: t.TempDir(), Endpoint: "http://" + nowhere, Token: "token"},
			request{ID: 1, Command: "get", ActionID: bytes.Repeat([]byte{1}, 32)}, request{ID: 2, Command: "close"})

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+nowhere+"/control", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}

		resp, err := (&http.Client{Transport: httptransport.Shared(), Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("the control request: %v", err)
		}

		_ = resp.Body.Close()

		return
	}

	t.Parallel()

	var (
		mu             sync.Mutex
		proxied, asked []string
	)

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		proxied = append(proxied, r.URL.Path)

		http.NotFound(w, r)
	}))
	defer proxy.Close()

	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		asked = append(asked, r.Header.Get("Authorization"))

		http.NotFound(w, r)
	}))
	defer node.Close()

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(strings.ToUpper(kv), "=")

		return name == "HTTP_PROXY" || name == "NO_PROXY" || name == "REQUEST_METHOD"
	}), noProxyChild+"=1", noProxyNode+"="+node.Listener.Addr().String(), "HTTP_PROXY="+proxy.URL)

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the child: %v\n%s", err, out)
	}

	mu.Lock()
	defer mu.Unlock()

	if !slices.Equal(proxied, []string{"/control"}) {
		t.Errorf("the proxy was asked for %q, want the control request alone", proxied)
	}

	if !slices.Equal(asked, []string{"Bearer token"}) {
		t.Errorf("the node was asked with %q, want the one request with the job's token", asked)
	}
}
