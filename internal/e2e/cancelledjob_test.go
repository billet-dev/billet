package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/fakeactions"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/simulated"
)

// startingHost holds each launch it is asked for until it is let through, a machine still starting.
type startingHost struct {
	provider.Provider

	asked   atomic.Int64
	through chan struct{}
}

func (h *startingHost) Launch(ctx context.Context, spec provider.Spec) (*provider.Instance, error) {
	h.asked.Add(1)
	select {
	case <-h.through:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	return h.Provider.Launch(ctx, spec)
}

// movingPlane is one address for whichever control plane serves now, so a node outlives a restart of it.
type movingPlane struct {
	addr string
	to   atomic.Pointer[string]
}

func newMovingPlane(t *testing.T) *movingPlane {
	t.Helper()

	m := &movingPlane{}
	wire := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host = "http", *m.to.Load()
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
	}
	srv := httptest.NewServer(wire)
	t.Cleanup(srv.Close)
	m.addr = strings.TrimPrefix(srv.URL, "http://")

	return m
}

// A RUNNER STARTED FOR A JOB THAT WAS CANCELLED BEFORE ANY RUNNER TOOK IT IS NEVER STRANDED. That job's
// completion names no runner and is not looked up, so the machine, wherever it was when the job was
// cancelled and whether or not the control plane still knew of it, takes another job or is retired, and
// its room comes back with nobody asked.
func TestACancelledJobsRunnerTakesAnotherJobOrIsRetired(t *testing.T) {
	const launchedFor, another int64 = 5401, 5402

	for _, tc := range []struct {
		name string
		// starting has the job cancelled while the machine starts, restarted has the control plane replaced
		// before it hears, and unreported loses the node's word that the launch succeeded.
		starting, restarted, unreported bool
	}{
		{name: "idle"},
		{name: "starting", starting: true},
		{name: "idle over a restart", restarted: true},
		{name: "starting over a restart", starting: true, restarted: true},
		{name: "unreported", unreported: true},
		{name: "unreported over a restart", unreported: true, restarted: true},
	} {
		for _, waiting := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, another job waiting %t", tc.name, waiting), func(t *testing.T) {
				host := &startingHost{through: make(chan struct{})}
				letThrough := sync.OnceFunc(func() { close(host.through) })
				machines := simulatedBackend(simulated.NewHost())
				opts := []stackOpt{overTheWire, func(c *stackConfig) { c.noFirstNode = true },
					withPlane(nodeplane.WithCommandTimeout(20 * time.Second)),
					withBackend(config.ProviderSimulated, func(t *testing.T, deployment string) provider.Provider {
						t.Helper()

						return machines(t, deployment)
					})}
				if tc.unreported {
					opts[2] = withPlane(nodeplane.WithCommandTimeout(3 * time.Second))
				}

				s := newStack(t, opts...)
				host.Provider = s.provider
				front := newMovingPlane(t)
				front.to.Store(&s.wireAddr)
				addr := front.addr
				if tc.unreported {
					addr = loseFirstLaunchReport(t, front.addr).addr
				}
				loop := startNodeLoop(t, testLogger(t), addr, nodeProcess{host: s.node,
					deployment: s.assembled.ctl.Deployment(), provider: host, kind: s.kind, hurry: make(chan struct{})})
				t.Cleanup(letThrough)
				s.assembled.awaitRegistered(t)
				stop := s.run(t)
				if !tc.starting {
					letThrough()
				}

				label := s.tiers[0].Label
				s.plane.queue(fakeactions.StatisticsJSON(1, 0),
					fakeactions.JobJSON("JobAvailable", launchedFor, "push", label))
				eventually(t, "a bid", func() bool { return containsID(s.plane.acquiredIDs(), launchedFor) })
				s.plane.queue(fakeactions.StatisticsJSON(0, 1), fakeactions.JobJSON("JobAssigned", launchedFor, "push", label))
				eventually(t, "the launch to reach the host", func() bool { return host.asked.Load() > 0 })
				if !tc.starting {
					s.awaitOneRunning(t)
				}
				if tc.unreported {
					eventually(t, "the node to take custody", func() bool { return len(loop.runner.CustodyLeases()) == 1 })
				}

				if tc.restarted {
					stop()
					s.closeDB()
					s = newStackIn(t, s.dir, s.plane, opts...)
					front.to.Store(&s.wireAddr)
					if !tc.starting {
						s.assembled.awaitRegistered(t)
					}
					s.run(t)
				}

				left := 0
				if waiting {
					left = 1
				}
				s.plane.queue(fakeactions.StatisticsJSON(0, left), fakeactions.JobFields{Result: "canceled"}.Apply(
					fakeactions.JobJSON("JobCompleted", launchedFor, "push", label)))
				if tc.starting {
					// SO THAT THE CANCELLATION IS HEARD FIRST, or as far as it can be.
					time.Sleep(time.Second)
					letThrough()
					// A node registers with a new control plane only once its launch has returned.
					s.assembled.awaitRegistered(t)
				}
				message := s.plane.lastQueued()
				eventually(t, "the cancellation to be acknowledged", func() bool {
					return slices.Contains(s.plane.ackedIDs(), message)
				})

				if waiting {
					var runner string
					eventually(t, "a runner for the job still waiting", func() bool {
						all, err := s.alloc.PoolRunners(t.Context(), label)
						if err != nil {
							return false
						}
						for i := range all {
							if all[i].Status == alloc.PoolRunnerIdle {
								runner = all[i].RunnerName
							}
						}

						return runner != ""
					})
					on := fakeactions.JobFields{RunnerID: 99, RunnerName: runner}
					s.plane.queue(fakeactions.StatisticsJSON(0, 1), on.Apply(fakeactions.JobJSON("JobStarted", another, "push", label)))
					on.Result = "succeeded"
					s.plane.queue(fakeactions.StatisticsJSON(0, 0), on.Apply(fakeactions.JobJSON("JobCompleted", another, "push", label)))
				}

				s.awaitGone(t)
				eventually(t, "the room to come back", func() bool {
					usage, err := s.alloc.Usage(t.Context())

					return err == nil && usage.VCPU == 0
				})
				eventually(t, "the node to hold nothing", func() bool {
					return len(loop.runner.CustodyLeases()) == 0 && len(loop.runner.RunningLeases()) == 0
				})
			})
		}
	}
}
