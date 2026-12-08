package nodeplane_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/server"
)

// recordJIT is a target whose GitHub record of run 31 answers as run says, or
// fails while failing is set.
type recordJIT struct {
	*targetJIT
	failing atomic.Bool
	run     server.WorkflowRun
}

func (r *recordJIT) WorkflowRun(context.Context, string, string, int64) (server.WorkflowRun, error) {
	if r.failing.Load() {
		return server.WorkflowRun{}, errors.New("github: 502 Bad Gateway")
	}

	return r.run, nil
}

func (r *recordJIT) DefaultBranch(context.Context, string, string) (string, error) {
	return "main", nil
}

// A BOUND JOB WHOSE RECORD COULD NOT BE READ IS ANSWERED COULD-NOT-TELL, NEVER
// UNPROVEN (#1679). A 200 naming the job unproven sent its node's restore to
// GitHub at once, which had never seen a key only the site's store held, and
// it was told "Cache not found", as in #1676. The node waits a could-not-tell
// out and asks again (internal/node's TestARestoreAfterACompletedSaveOutlastsA
// PlaneThatCouldNotAnswer). A record that was read and decided unproven, a
// fork's pull request, is still answered as one.
func TestABoundJobWhoseRecordCouldNotBeReadIsCouldNotTell(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name    string
		failing bool
		run     server.WorkflowRun
	}{
		{"a record that could not be read", true, server.WorkflowRun{}},
		{"a fork's pull request, read and decided", false, server.WorkflowRun{ID: 31, Event: "pull_request",
			HeadBranch: "feature", Repository: "acme/api", HeadRepository: "someone/api",
			PullRequests: []server.RunPullRequest{{Number: 7, Base: "main"}}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			store := &fakeStore{lease: &alloc.Lease{
				ID: "l1", Tier: "billet-2vcpu", Node: "n1", Epoch: 1, RequestID: 7,
			}}
			log := slog.New(slog.DiscardHandler)
			p := nodeplane.New(log, deployment, time.Minute, nodeplane.WithTierCatalog([]config.Tier{{
				Label: "billet-2vcpu", Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux,
				VCPU: 2, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64",
				Cache:      &config.TierCache{Publish: config.CachePublishDefaultBranch},
				CacheScope: &config.CacheScope{Owner: "acme", Repository: "api"},
			}}))
			jit := &recordJIT{targetJIT: &targetJIT{}, run: c.run}
			jit.failing.Store(c.failing)
			srv := httptest.NewServer(nodeplane.Handler(log, p, store, jit))
			t.Cleanup(srv.Close)
			client := dial(t, srv.URL)

			// BOUND: JobStarted named the job and what it said about it.
			if err := store.RegisterPoolRunner(t.Context(), alloc.PoolRunner{
				RunnerName: "billet-l1", LeaseID: "l1", Tier: "billet-2vcpu", RunID: 31, JobID: "job-7",
				Identity: alloc.JobIdentity{Owner: "acme", Repository: "api", Event: "pull_request"},
			}); err != nil {
				t.Fatalf("record the bound runner: %v", err)
			}

			a, err := client.CacheAuthority(t.Context(), "l1")
			if c.failing {
				if err == nil || !strings.Contains(err.Error(), "could not be read") {
					t.Fatalf("a bound job whose record could not be read was answered %+v, err %v; want an "+
						"error saying it could not be read, never an answer", a, err)
				}

				// AND ASKED AGAIN WITHIN THE MEMORY'S WHILE, STILL COULD-NOT-TELL: the
				// undecided answer it keeps is never handed out as an answer.
				if again, err := client.CacheAuthority(t.Context(), "l1"); err == nil {
					t.Errorf("asked again, the job was answered %+v; want could-not-tell", again)
				}

				return
			}

			if err != nil || a.Proven || a.JobID != "job-7" {
				t.Errorf("a fork's pull request was answered %+v, err %v; want job-7, unproven, no error", a, err)
			}
		})
	}
}
