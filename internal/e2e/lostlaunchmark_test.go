package e2e

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/fakeactions"
	"github.com/billet-dev/billet/internal/provider"
)

// launchMarks stands between a node and its control plane and decides what the node hears of the first
// lease it marks launching; everything else passes through.
type launchMarks struct {
	addr string

	mu    sync.Mutex
	first string
	asked map[string]int
}

// answerFirstLaunchMark serves the wire at addr with the first mark answered by first.
func answerFirstLaunchMark(t *testing.T, addr string,
	first func(w http.ResponseWriter, r *http.Request, wire http.Handler),
) *launchMarks {
	t.Helper()

	wire := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: addr})
	marks := &launchMarks{asked: map[string]int{}}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lease, marking := strings.CutSuffix(r.URL.Path, "/advance")
		if !marking {
			wire.ServeHTTP(w, r)

			return
		}

		lease = lease[strings.LastIndex(lease, "/")+1:]

		marks.mu.Lock()
		if marks.first == "" {
			marks.first = lease
		}
		isFirst := marks.first == lease
		marks.asked[lease]++
		marks.mu.Unlock()

		if isFirst {
			first(w, r, wire)

			return
		}

		wire.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	marks.addr = strings.TrimPrefix(srv.URL, "http://")

	return marks
}

// seen answers the first lease marked and how often each was.
func (m *launchMarks) seen() (string, map[string]int) {
	m.mu.Lock()
	defer m.mu.Unlock()

	asked := make(map[string]int, len(m.asked))
	for id, n := range m.asked {
		asked[id] = n
	}

	return m.first, asked
}

// A LAUNCH WHOSE MARK COMMITTED AND WHOSE ANSWER WAS AN ERROR SETTLES BY ITSELF. The control plane
// answers a mark that ran out of time with an error, and the ledger may have moved the lease to
// launching first. The node then starts nothing: that lease ends as a failed launch with its room
// given back, no machine is ever made for it, and the job runs on a lease of its own after it.
func TestALaunchWhoseMarkWasLostAfterItCommittedSettlesAndItsJobStillRuns(t *testing.T) {
	const request int64 = 5101

	s, _, gate := simulatedStack(t, overTheWire, func(c *stackConfig) { c.noFirstNode = true })

	committed := make(chan int, 1)
	marks := answerFirstLaunchMark(t, s.wireAddr, func(w http.ResponseWriter, r *http.Request, wire http.Handler) {
		answer := httptest.NewRecorder()
		wire.ServeHTTP(answer, r)

		select {
		case committed <- answer.Code:
		default:
		}

		w.WriteHeader(http.StatusGatewayTimeout)
	})

	startNodeLoop(t, testLogger(t), marks.addr, nodeProcess{host: s.node, deployment: s.assembled.ctl.Deployment(),
		provider: s.provider, kind: config.ProviderSimulated, hurry: s.hurry})
	s.assembled.awaitRegistered(t)

	stop := s.run(t)
	defer stop()

	s.plane.queue(fakeactions.StatisticsJSON(1, 0),
		fakeactions.JobJSON("JobAvailable", request, "push", simulatedTier))

	deadline := time.Now().Add(30 * time.Second)
	for !containsID(s.plane.acquiredIDs(), request) {
		if time.Now().After(deadline) {
			t.Fatal("billet never bid for the job")
		}

		time.Sleep(50 * time.Millisecond)
	}

	s.plane.queue(fakeactions.StatisticsJSON(0, 1),
		fakeactions.JobJSON("JobAssigned", request, "push", simulatedTier))

	select {
	case code := <-committed:
		if code != http.StatusNoContent {
			t.Fatalf("the ledger answered the first mark %d, so nothing committed and this proves nothing", code)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("no launch was ever marked")
	}

	lost, _ := marks.seen()

	// SETTLED ON THE LAUNCH'S OWN FAILURE, never by a lease's expiry.
	deadline = time.Now().Add(20 * time.Second)
	for {
		outcome, err := s.alloc.HistoryOutcome(t.Context(), lost)
		if err == nil && outcome == string(alloc.PhaseFailed) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the lease whose mark was lost never settled: outcome %q, %v", outcome, err)
		}

		time.Sleep(20 * time.Millisecond)
	}

	if reason, err := s.alloc.HistoryFailureReason(t.Context(), lost); err != nil || reason != alloc.LaunchFailedReason {
		t.Errorf("it is recorded as %q (%v), want %q", reason, err, alloc.LaunchFailedReason)
	}

	// THE JOB IS NOT STRANDED: it runs, on another lease.
	runner := s.awaitOneRunning(t)[0]
	leaseID, _ := provider.LeaseOf(runner)
	if leaseID == "" || leaseID == lost {
		t.Fatalf("the job runs on lease %q; the lease whose mark was lost is %q", leaseID, lost)
	}

	started := fakeactions.JobFields{RunnerID: 99, RunnerName: runner}
	s.plane.queue(fakeactions.StatisticsJSON(0, 1),
		started.Apply(fakeactions.JobJSON("JobStarted", request, "push", simulatedTier)))

	deadline = time.Now().Add(20 * time.Second)
	for {
		rec, err := s.alloc.Job(t.Context(), leaseID)
		if err == nil && rec.StartedAt != "" && rec.Job.JobID == fmt.Sprintf("job-%d", request) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the job never started on the lease after it: %+v, %v", rec, err)
		}

		time.Sleep(20 * time.Millisecond)
	}

	// ONLY THAT LEASE IS CHARGED, so the other's room came back.
	usage, err := s.alloc.Usage(t.Context())
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if usage.VCPU != 2 {
		t.Errorf("%d vCPU are charged with one 2 vCPU job running", usage.VCPU)
	}

	// ASKED AGAIN, THE ENDED LEASE AUTHORISES NOTHING, and the node asked for it once.
	if err := s.alloc.Advance(t.Context(), lost, 1, alloc.PhaseLaunching); err == nil {
		t.Error("the ended lease may be launched again")
	}
	if made := gate.launches(); made[provider.InstanceName(lost)] != 0 || made[runner] != 1 {
		t.Errorf("machines asked for: %v, want none for the lost lease and one for the job's", made)
	}
	if _, asked := marks.seen(); asked[lost] != 1 || asked[leaseID] != 1 {
		t.Errorf("each lease is marked launching once, got %v", asked)
	}
}
