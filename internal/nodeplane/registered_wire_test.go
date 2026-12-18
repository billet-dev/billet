package nodeplane_test

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
)

// THE WIRE'S OWN REGISTRATION IS TOLD TOO (#2279), settled: a node registering over HTTP, the path
// every real node takes, wakes the hook with its target there.
func TestARegistrationOverTheWireIsTold(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)

	told := make(chan bool, 4)

	var p *nodeplane.Plane

	p = nodeplane.New(log, deployment, time.Minute, nodeplane.WithTierCatalog([]config.Tier{{
		Label: "billet-2vcpu", Provider: config.ProviderDocker, GuestOS: config.GuestLinux,
		VCPU: 2, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64",
	}}), nodeplane.WithRegistered(func(node string) {
		_, ok := p.WorkspaceTargetOf(node)
		told <- ok
	}))
	srv := httptest.NewServer(nodeplane.Handler(log, p, &fakeStore{}, nil))

	t.Cleanup(srv.Close)

	body := fmt.Sprintf(`{"version":%d,"node":"n1","provider":"docker","deployment":%q,"vcpu":8,"memory":34359738368}`,
		nodeapi.Version, deployment)

	// THE SERVER'S OWN CLIENT, bounded, so a registration that never answers fails here.
	client := srv.Client()
	client.Timeout = 10 * time.Second

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/v1/register",
		strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the registration answered %d", resp.StatusCode)
	}

	select {
	case ok := <-told:
		if !ok {
			t.Error("a registration over the wire was told before it settled: no target")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a registration over the wire was never told")
	}
}
