package awscreds

import (
	"context"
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

const noProxyChild = "BILLET_TEST_IMDS_NO_PROXY_CHILD"

// THE METADATA SERVICE IS NEVER ASKED THROUGH A PROXY (#2618), by any of the package's
// readers. In a process of its own, since net/http reads the proxy's environment once; and
// the control request proves that process does proxy.
func TestTheMetadataServiceIsNeverAskedThroughAProxy(t *testing.T) {
	// TEST-NET-1: nothing answers there, and unlike loopback net/http proxies it.
	const nowhere = "http://192.0.2.1"

	if os.Getenv(noProxyChild) != "" {
		// A BOUND EACH: one they shared would be spent by the first, and the rest never sent.
		for name, ask := range map[string]func(context.Context) error{
			"the role's credentials": func(ctx context.Context) error {
				_, err := (&IMDS{Endpoint: nowhere + "/role"}).Credentials(ctx)
				return err
			},
			"the identity document": func(ctx context.Context) error {
				_, _, err := InstanceIdentity(ctx, nowhere+"/identity")
				return err
			},
			"the public address": func(ctx context.Context) error {
				_, _, err := InstancePublicIPv4(ctx, nowhere+"/address")
				return err
			},
		} {
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			if ask(ctx) == nil {
				t.Errorf("%s: answered", name)
			}

			cancel()
		}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, nowhere+"/control", http.NoBody)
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
		mu    sync.Mutex
		asked []string
	)

	proxy := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		asked = append(asked, r.URL.Path)
	}))
	defer proxy.Close()

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(strings.ToUpper(kv), "=")

		return name == "HTTP_PROXY" || name == "NO_PROXY" || name == "REQUEST_METHOD"
	}), noProxyChild+"=1", "HTTP_PROXY="+proxy.URL)

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the child: %v\n%s", err, out)
	}

	mu.Lock()
	defer mu.Unlock()

	if !slices.Equal(asked, []string{"/control"}) {
		t.Errorf("the proxy was asked for %q, want the control request alone", asked)
	}
}
