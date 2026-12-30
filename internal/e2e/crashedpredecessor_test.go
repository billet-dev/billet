package e2e

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/fakeactions"
	"github.com/billet-dev/billet/internal/nodeending"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/simulated"
)

// neverWithdrawing is a way to the plane at addr on which no process's withdrawal arrives.
func neverWithdrawing(t *testing.T, addr string) string {
	t.Helper()

	wire := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: addr})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/withdraw") {
			w.WriteHeader(http.StatusNotFound)

			return
		}
		wire.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	return strings.TrimPrefix(srv.URL, "http://")
}

// A JOB KEEPS ITS HOST'S PROCESS when another host registers under the node's name. The process it was
// given to ended without a word, the next one of that host took it over, and the other host, which has
// neither the machine nor a secret, replaces that one: the job's lease moves to the process that holds
// its machine, on the ended process's secret, and never to the other host's.
func TestAJobStaysWithItsHostWhenAnotherTakesTheNodesName(t *testing.T) {
	const requestID = 7011

	s, _, _ := simulatedStack(t, overTheWire, func(c *stackConfig) { c.noFirstNode = true })

	secret := func() nodeending.CustodySecret {
		t.Helper()

		made, err := nodeending.NewCustodySecret()
		if err != nil {
			t.Fatal(err)
		}

		return made
	}
	start := func(addr string, p provider.Provider, custody app.NodeCustody) (*nodeLoop, func()) {
		t.Helper()

		hurry := make(chan struct{})
		loop := startNodeLoop(t, testLogger(t), addr, nodeProcess{host: s.node,
			deployment: s.assembled.ctl.Deployment(), provider: p, kind: config.ProviderSimulated,
			hurry: hurry, supersedable: true, custody: custody})
		ended := false
		end := func() {
			if !ended {
				ended = true
				close(hurry)
			}
			loop.stop()
		}
		t.Cleanup(end)
		waitUntil(t, "the process to be the one the plane talks to", func() bool {
			return s.wire.CurrentIncarnationForTest(s.node) == loop.incarnation
		})

		return loop, end
	}

	given := secret()
	first, end := start(neverWithdrawing(t, s.wireAddr), s.provider, app.NodeCustody{Secret: given})
	stop := s.run(t)
	t.Cleanup(stop)

	s.plane.queue(fakeactions.StatisticsJSON(1, 0),
		fakeactions.JobJSON("JobAvailable", requestID, "push", simulatedTier))
	waitUntil(t, "billet to bid for the available job", func() bool { return len(s.plane.acquiredIDs()) > 0 })
	s.plane.queue(fakeactions.StatisticsJSON(0, 1),
		fakeactions.JobJSON("JobAssigned", requestID, "push", simulatedTier))

	name := s.awaitOneRunning(t)[0]
	leaseID, ours := provider.LeaseOf(name)
	if !ours {
		t.Fatalf("instance %q does not carry a lease", name)
	}
	s.plane.setRunnerBusy(true)
	waitUntil(t, "the lease to be the first process's", func() bool {
		return s.wire.OwnsForTest(leaseID, s.node, first.incarnation)
	})

	// HOLDING ITS JOB, it ends, and the plane never hears that it left, as of one that crashed.
	end()

	held, _ := start(s.wireAddr, s.provider, app.NodeCustody{Secret: secret(),
		Predecessors: []nodeending.CustodySecret{given}})
	waitUntil(t, "the host's next process to take the job over", func() bool {
		lease, err := s.alloc.Lease(t.Context(), leaseID)

		return err == nil && lease.Phase == alloc.PhaseCustody &&
			slices.Contains(held.runner.CustodyLeases(), leaseID)
	})
	if s.wire.OwnsForTest(leaseID, s.node, held.incarnation) {
		t.Fatal("the plane gave the lease to the next process already, so nothing is left to claim")
	}

	elsewhere, err := simulated.New(s.assembled.ctl.Deployment(), simulated.WithLogger(testLogger(t)))
	if err != nil {
		t.Fatal(err)
	}
	other, _ := start(s.wireAddr, elsewhere, app.NodeCustody{Secret: secret()})

	waitUntil(t, "the lease to be the process's that holds its machine", func() bool {
		return s.wire.OwnsForTest(leaseID, s.node, held.incarnation)
	})
	// WHICH MAY RENEW IT, though another host has the node's name.
	lease, err := s.alloc.Lease(t.Context(), leaseID)
	if err != nil {
		t.Fatal(err)
	}
	was := readExpiry(t, s.db, leaseID)
	if err := held.runner.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}
	if got := readExpiry(t, s.db, leaseID); got <= was {
		t.Errorf("the lease in %s runs out at %s still, so its holder did not renew it", lease.Phase, got)
	}
	if got := other.runner.CustodyLeases(); len(got) != 0 {
		t.Errorf("the other host holds %v", got)
	}
	if got := s.awaitOneRunning(t); got[0] != name {
		t.Errorf("%q runs, want the job's own %q", got, name)
	}
}
