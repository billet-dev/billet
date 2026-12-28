package nodeclient_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/lease"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeclient"
)

// changes are the calls whose answer carries nothing but that it was done.
func changes(c *nodeclient.Client) map[string]func(context.Context) error {
	return map[string]func(context.Context) error{
		"result":    func(ctx context.Context) error { return c.Report(ctx, nodeapi.CommandResult{ID: "c1"}) },
		"withdraw":  c.Withdraw,
		"bind":      func(ctx context.Context) error { return c.Bind(ctx, "l1", 1, "n1") },
		"advance":   func(ctx context.Context) error { return c.Advance(ctx, "l1", 1, alloc.PhaseLaunching) },
		"heartbeat": func(ctx context.Context) error { return c.Heartbeat(ctx, "l1", 1) },
		"failure":   func(ctx context.Context) error { return c.MarkFailure(ctx, "l1", 1, "launch_failed") },
		"resize": func(ctx context.Context) error {
			return c.Resize(ctx, "l1", 1, "m7i.xlarge", 4, 16*config.GiB)
		},
		"release": func(ctx context.Context) error { return c.Release(ctx, "l1", 1, alloc.PhaseDone) },
		"usage": func(ctx context.Context) error {
			return c.RecordLeaseUsage(ctx, "l1", 1,
				alloc.JobUsage{Source: alloc.UsageSourceHost, Samples: 1, IntervalMillis: 1000}, nil)
		},
		"guest":  func(ctx context.Context) error { return c.RecordGuestReport(ctx, "l1", 1, alloc.GuestReport{}) },
		"egress": func(ctx context.Context) error { return c.RecordLeaseEgress(ctx, "l1", 1, alloc.JobEgress{}) },
		"cache": func(ctx context.Context) error {
			return c.RecordCacheObservation(ctx, "l1", 1, alloc.CacheObservation{ImageCache: alloc.ImageCacheCold})
		},
		"cache-store": func(ctx context.Context) error {
			return c.ReportCacheStore(ctx, alloc.CacheStoreReport{Store: "ceph", State: lease.CacheStoreOpen, Since: time.Unix(1, 0)})
		},
		"workspace-egress": func(ctx context.Context) error {
			return c.ReportWorkspaceEgress(ctx, alloc.WorkspaceEgressReport{})
		},
		"memory": func(ctx context.Context) error { return c.ReportMemory(ctx, nodeapi.MemoryReportRequest{}) },
		"logs": func(ctx context.Context) error {
			refused, err := c.ShipLogChunk(ctx, "l1", 1, []byte("x"))
			if refused {
				return errors.Join(nodeclient.ErrRefused, err)
			}

			return err
		},
		"trusted-runner-group": func(ctx context.Context) error {
			return c.ValidateTrustedRunnerGroup(ctx, "t", "g", nil)
		},
		"remove":         func(ctx context.Context) error { return c.RemoveRunner(ctx, "l1", 91, "billet-l1") },
		"ensure removed": func(ctx context.Context) error { return c.EnsureRunnerRemoved(ctx, "l1") },
	}
}

// answeringPlane registers a node and answers everything else with answer, keeping what it was asked.
type answeringPlane struct {
	answer http.HandlerFunc

	mu    sync.Mutex
	asked []string
}

func (p *answeringPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/register" {
		w.Header().Set("Content-Type", "application/json")

		if err := json.NewEncoder(w).Encode(nodeapi.RegisterResponse{
			Version: nodeapi.Version, LeaseTTLSeconds: 60, PollSeconds: 30,
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}

		return
	}

	p.mu.Lock()
	p.asked = append(p.asked, r.URL.Path)
	p.mu.Unlock()

	p.answer(w, r)
}

func (p *answeringPlane) paths() []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return slices.Clone(p.asked)
}

// A NODE'S CHANGE IS DONE ONLY WHEN THE CONTROL PLANE SAYS SO, WITH 204, and a redirect is not
// followed to somebody else's 204 (#2688). Each call is asked over HTTP, so one that stopped sending
// anything would not pass for one that was answered.
func TestAChangeIsDoneOnlyOnNoContentFromTheControlPlane(t *testing.T) {
	t.Parallel()

	const elsewhere = "/elsewhere"

	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		done   bool
	}{
		"no content":                            {answer: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }, done: true},
		"nothing at all, which is an empty 200": {answer: func(http.ResponseWriter, *http.Request) {}},
		"accepted":                              {answer: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) }},
		"a redirect to a no content": {answer: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == elsewhere {
				w.WriteHeader(http.StatusNoContent)

				return
			}

			http.Redirect(w, r, elsewhere, http.StatusTemporaryRedirect)
		}},
	} {
		for _, supplied := range []bool{false, true} {
			for call := range changes(nil) {
				t.Run(name+"/"+call, func(t *testing.T) {
					t.Parallel()

					plane := &answeringPlane{answer: tc.answer}
					srv := httptest.NewServer(plane)
					t.Cleanup(srv.Close)

					opts := nodeclient.Options{Base: srv.URL, Node: "n1"}
					if supplied {
						opts.HTTP = &http.Client{Transport: srv.Client().Transport}
					}

					c, err := nodeclient.New(opts)
					if err != nil {
						t.Fatalf("new client: %v", err)
					}

					if err := c.Register(t.Context(), testRegistration()); err != nil {
						t.Fatalf("register: %v", err)
					}

					err = changes(c)[call](t.Context())
					if (err == nil) != tc.done {
						t.Errorf("answered %v, want done %t", err, tc.done)
					}

					// NOR A VERDICT: a node ends a machine or gives up a lease on one of these.
					for _, named := range []error{
						nodeclient.ErrRefused, nodeclient.ErrSuperseded, nodeclient.ErrUnregistered,
						nodeclient.ErrUnauthenticated, alloc.ErrLeaseNotFound, alloc.ErrFenced, alloc.ErrForceRelease,
					} {
						if errors.Is(err, named) {
							t.Errorf("answered %v, which a node reads as %q", err, named)
						}
					}

					asked := plane.paths()
					if len(asked) == 0 {
						t.Error("the control plane was not asked")
					}

					if slices.Contains(asked, elsewhere) {
						t.Error("the node followed the redirect")
					}

					if supplied && opts.HTTP.CheckRedirect != nil {
						t.Error("the caller's own client was changed")
					}
				})
			}
		}
	}
}
