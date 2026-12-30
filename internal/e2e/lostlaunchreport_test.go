package e2e

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/fakeactions"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/provider"
)

// lostLaunchReport stands between a node and its control plane, and loses what the node reports of
// the first launch it was given; everything else passes through.
type lostLaunchReport struct {
	addr string

	mu     sync.Mutex
	launch string
	lost   bool
}

func loseFirstLaunchReport(t *testing.T, addr string) *lostLaunchReport {
	t.Helper()

	wire := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: addr})
	l := &lostLaunchReport{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/poll"):
			answer := httptest.NewRecorder()
			wire.ServeHTTP(answer, r)

			var cmd nodeapi.Command
			if json.Unmarshal(answer.Body.Bytes(), &cmd) == nil && cmd.Kind == nodeapi.CommandLaunch {
				l.mu.Lock()
				if l.launch == "" {
					l.launch = cmd.ID
				}
				l.mu.Unlock()
			}

			for name, values := range answer.Header() {
				w.Header()[name] = values
			}
			w.WriteHeader(answer.Code)
			answerWith(w, answer.Body.Bytes())

		case strings.HasSuffix(r.URL.Path, "/result"):
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)

				return
			}

			var res nodeapi.CommandResult
			l.mu.Lock()
			lose := json.Unmarshal(body, &res) == nil && l.launch != "" && res.ID == l.launch
			l.lost = l.lost || (lose && res.OK)
			l.mu.Unlock()

			if lose {
				w.WriteHeader(http.StatusGatewayTimeout)

				return
			}

			r.Body = io.NopCloser(bytes.NewReader(body))
			wire.ServeHTTP(w, r)

		default:
			wire.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	l.addr = strings.TrimPrefix(srv.URL, "http://")

	return l
}

func (l *lostLaunchReport) happened() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.lost
}

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()

	for deadline := time.Now().Add(30 * time.Second); !is(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited 30 s for %s", what)
		}
	}
}

// A JOB WHOSE LAUNCH REPORT WAS LOST ENDS ITS OWN MACHINE AND NO OTHER'S. The control plane gives the
// lease to its node's custody and holds it no more, so its completion finds it in the ledger: one
// that names the runner ends that machine and gives its room back, and one of another job, which
// only has the number the machine was launched for and names no runner, ends nothing and asks nothing.
func TestAJobWhoseLaunchReportWasLostEndsItsOwnMachine(t *testing.T) {
	const launchedFor, ran int64 = 5301, 5302

	for _, tc := range []struct {
		name string
		// swapped is GitHub giving the machine another job, and unheard that job's start not having
		// reached billet when the first job's completion does, so that nothing here can say it has one.
		swapped, unheard bool
	}{
		{"its own job", false, false},
		{"another job first", true, false},
		{"another job billet has not heard of", true, true},
	} {
		swapped := tc.swapped
		t.Run(tc.name, func(t *testing.T) {
			s, _, gate := simulatedStack(t, overTheWire, func(c *stackConfig) { c.noFirstNode = true },
				withPlane(nodeplane.WithCommandTimeout(3*time.Second)))
			wire := loseFirstLaunchReport(t, s.wireAddr)
			loop := startNodeLoop(t, testLogger(t), wire.addr, nodeProcess{host: s.node,
				deployment: s.assembled.ctl.Deployment(), provider: s.provider, kind: config.ProviderSimulated,
				hurry: s.hurry})
			s.assembled.awaitRegistered(t)
			defer s.run(t)()

			s.plane.queue(fakeactions.StatisticsJSON(1, 0),
				fakeactions.JobJSON("JobAvailable", launchedFor, "push", simulatedTier))
			eventually(t, "a bid", func() bool { return containsID(s.plane.acquiredIDs(), launchedFor) })
			s.plane.queue(fakeactions.StatisticsJSON(0, 1),
				fakeactions.JobJSON("JobAssigned", launchedFor, "push", simulatedTier))

			runner := s.awaitOneRunning(t)[0]
			leaseID, _ := provider.LeaseOf(runner)
			eventually(t, "the node to take custody of the launch it could not report", func() bool {
				return wire.happened() && slices.Contains(loop.runner.CustodyLeases(), leaseID)
			})

			job := launchedFor
			if swapped {
				job = ran
			}
			on := fakeactions.JobFields{RunnerID: 99, RunnerName: runner}
			s.plane.setRunnerBusy(true)
			starts := func() {
				s.plane.queue(fakeactions.StatisticsJSON(0, 1),
					on.Apply(fakeactions.JobJSON("JobStarted", job, "push", simulatedTier)))
				eventually(t, "the job's start on record", func() bool {
					row, err := s.alloc.PoolRunnerByLease(t.Context(), leaseID)

					return err == nil && row.Status == alloc.PoolRunnerBusy
				})
			}
			if !tc.unheard {
				starts()
			}

			if swapped {
				// NOT A CANCELLATION where the start is unheard, for which an idle runner is withdrawn.
				result := map[bool]string{false: "canceled", true: "failed"}[tc.unheard]
				s.plane.queue(fakeactions.StatisticsJSON(0, 1), fakeactions.JobFields{Result: result}.Apply(
					fakeactions.JobJSON("JobCompleted", launchedFor, "push", simulatedTier)))
				message := s.plane.lastQueued()
				eventually(t, "that completion's message to be acknowledged", func() bool {
					return slices.Contains(s.plane.ackedIDs(), message)
				})
				if owed, err := s.db.PendingCompletions(t.Context(), simulatedTier); err != nil || len(owed) != 0 {
					t.Errorf("a completion that named no runner is on record: %+v, %v", owed, err)
				}
				// AS LONG AS A RETRY WOULD TAKE, since one that is asked again is what would end it.
				time.Sleep(2 * time.Second)

				if got, err := s.alloc.Lease(t.Context(), leaseID); err != nil || got.ID != leaseID {
					t.Fatalf("another job's completion ended the lease: %+v, %v", got, err)
				}
				if got := s.awaitOneRunning(t); got[0] != runner {
					t.Fatalf("%q runs, want %q still", got, runner)
				}
				if tc.unheard {
					if got := s.plane.refusals(); got != 0 {
						t.Errorf("GitHub was asked %d times to remove the runner, want never", got)
					}
					starts()
				}
			}

			s.plane.setRunnerBusy(false)
			on.Result = "succeeded"
			s.plane.queue(fakeactions.StatisticsJSON(0, 0),
				on.Apply(fakeactions.JobJSON("JobCompleted", job, "push", simulatedTier)))

			s.awaitGone(t)
			eventually(t, "the lease to end as done", func() bool {
				outcome, err := s.alloc.HistoryOutcome(t.Context(), leaseID)

				return err == nil && outcome == string(alloc.PhaseDone)
			})
			eventually(t, "the room to come back", func() bool {
				usage, err := s.alloc.Usage(t.Context())

				return err == nil && usage.VCPU == 0
			})
			eventually(t, "the node to hold nothing", func() bool {
				return len(loop.runner.CustodyLeases()) == 0 && len(loop.runner.RunningLeases()) == 0
			})
			if made := gate.launches(); len(made) != 1 || made[runner] != 1 {
				t.Errorf("machines asked for: %v, want the one", made)
			}
		})
	}
}
