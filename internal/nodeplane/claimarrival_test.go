package nodeplane

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// A CLAIM IS STAMPED WITH WHEN ITS REQUEST REACHED ITS ROUTE (#2256), before the guard takes the
// plane's lock: a report that waited on that lock a minute is stamped with its arrival, not with
// when it got through, so a report the node read before an idle stop's cordon cannot pass for one
// read after it.
func TestAClaimIsStampedWithItsRequestsArrival(t *testing.T) {
	t.Parallel()

	var (
		mu    sync.Mutex
		now   = time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC)
		armed bool
		read  = make(chan struct{})
	)

	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		if armed {
			armed = false
			close(read)
		}

		return now
	}

	p := testPlane(t, WithClock(clock), WithRegistrar(newLedger()))
	register(t, p, "host", config.ProviderDocker)

	p.mu.Lock()
	n := p.nodes["host"]
	n.incarnation, n.wireVersion = "process-a", nodeapi.Version
	p.mu.Unlock()

	srv := httptest.NewServer(Handler(slog.New(slog.DiscardHandler), p, nil, nil))
	t.Cleanup(srv.Close)

	body, err := json.Marshal(nodeapi.UpgradeClaimRequest{State: "none"})
	if err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/v1/nodes/host/upgrade-claim",
		bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(nodeapi.HeaderIncarnation, "process-a")

	arrival := now

	// THE PLANE'S LOCK HELD as its ledger work holds it, so the request waits in the guard.
	p.mu.Lock()

	mu.Lock()
	armed = true
	mu.Unlock()

	answered := make(chan int, 1)

	go func() {
		resp, err := wireClient.Do(req)
		if err != nil {
			answered <- 0

			return
		}

		_ = resp.Body.Close()
		answered <- resp.StatusCode
	}()

	select {
	case <-read:
	case <-time.After(10 * time.Second):
		p.mu.Unlock()
		t.Fatal("the request read no time before it waited on the plane's lock")
	}

	mu.Lock()
	now = now.Add(time.Minute)
	mu.Unlock()

	p.mu.Unlock()

	if status := <-answered; status != http.StatusNoContent && status != http.StatusOK {
		t.Fatalf("the report answered %d", status)
	}

	c, held := p.ContactOf("host")
	if !held || !c.ClaimAt.Equal(arrival) || !c.ClaimNone {
		t.Fatalf("a report that waited a minute on the plane's lock reads %+v, want stamped at its arrival %s",
			c, arrival)
	}
}
