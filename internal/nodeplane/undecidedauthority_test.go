package nodeplane_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/server"
)

// recordJIT is a target whose GitHub record of run 31 answers as run says, or
// fails with err when it is set, counting the reads.
type recordJIT struct {
	*targetJIT
	err   error
	run   server.WorkflowRun
	reads atomic.Int64
}

func (r *recordJIT) WorkflowRun(context.Context, string, string, int64) (server.WorkflowRun, error) {
	r.reads.Add(1)
	if r.err != nil {
		return server.WorkflowRun{}, r.err
	}

	return r.run, nil
}

func (r *recordJIT) DefaultBranch(context.Context, string, string) (string, error) {
	return "main", nil
}

// A BOUND JOB WHOSE RECORD COULD NOT BE READ IS ANSWERED COULD-NOT-TELL, NEVER
// UNPROVEN (#1679). A 200 naming the job unproven sent its node's restore to
// GitHub at once, which had never seen a key only the site's store held, and it
// was told "Cache not found", as in #1676; the node waits a could-not-tell out
// and asks again (internal/node's
// TestARestoreAfterACompletedSaveOutlastsAPlaneThatCouldNotAnswer). But a read
// GitHub will refuse again, a job the tier's scope does not cover, and a record
// read and decided unproven, a fork's pull request, are settled answers, given
// as one at once: waiting on them would hold every such job a minute.
func TestABoundJobWhoseRecordCouldNotBeReadIsCouldNotTell(t *testing.T) {
	t.Parallel()

	ours := alloc.JobIdentity{Owner: "acme", Repository: "api", Event: "pull_request",
		WorkflowRef: "acme/api/.github/workflows/ci.yml@refs/pull/7/merge"}

	for _, c := range []struct {
		name      string
		identity  alloc.JobIdentity
		err       error
		run       server.WorkflowRun
		couldNot  bool
		wantReads int64
	}{
		{name: "a record that could not be read", identity: ours,
			err: errors.New("github: 502 Bad Gateway"), couldNot: true, wantReads: 1},
		{name: "a record GitHub refused", identity: ours,
			err:       fmt.Errorf("scaleset: %w: HTTP 403: Resource not accessible", server.ErrRunRecordRefused),
			wantReads: 1},
		{name: "a job the tier's scope does not cover", err: errors.New("github: 502 Bad Gateway"),
			identity: alloc.JobIdentity{Owner: "acme", Repository: "web", Event: "pull_request",
				WorkflowRef: "acme/web/.github/workflows/ci.yml@refs/pull/7/merge"}},
		{name: "a job of another owner", err: errors.New("github: 502 Bad Gateway"),
			identity: alloc.JobIdentity{Owner: "someone", Repository: "api", Event: "pull_request",
				WorkflowRef: "someone/api/.github/workflows/ci.yml@refs/pull/7/merge"}},
		// THE SCOPE IS GITHUB'S, WHICH IGNORES CASE: a job JobStarted named in other
		// letters is in scope, and read.
		{name: "a job in scope named in other letters", err: errors.New("github: 502 Bad Gateway"),
			identity: alloc.JobIdentity{Owner: "Acme", Repository: "API", Event: "pull_request",
				WorkflowRef: "Acme/API/.github/workflows/ci.yml@refs/pull/7/merge"},
			couldNot: true, wantReads: 1},
		{name: "a fork's pull request, read and decided", identity: ours, wantReads: 1,
			run: server.WorkflowRun{ID: 31, Event: "pull_request", HeadBranch: "feature",
				Repository: "acme/api", HeadRepository: "someone/api", Path: ".github/workflows/ci.yml",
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
			jit := &recordJIT{targetJIT: &targetJIT{}, err: c.err, run: c.run}
			srv := httptest.NewServer(nodeplane.Handler(log, p, store, jit))
			t.Cleanup(srv.Close)
			client := dial(t, srv.URL)

			// BOUND: JobStarted named the job and what it said about it.
			if err := store.RegisterPoolRunner(t.Context(), alloc.PoolRunner{
				RunnerName: "billet-l1", LeaseID: "l1", Tier: "billet-2vcpu", RunID: 31, JobID: "job-7",
				Identity: c.identity,
			}); err != nil {
				t.Fatalf("record the bound runner: %v", err)
			}

			a, err := client.CacheAuthority(t.Context(), "l1")
			if reads := jit.reads.Load(); reads != c.wantReads {
				t.Errorf("GitHub's record was read %d times, want %d", reads, c.wantReads)
			}

			if c.couldNot {
				if err == nil || !strings.Contains(err.Error(), "could not be read") {
					t.Fatalf("a bound job whose record could not be read was answered %+v, err %v; want an "+
						"error saying it could not be read, never an answer", a, err)
				}

				// AND ASKED AGAIN WITHIN THE MEMORY'S WHILE, STILL COULD-NOT-TELL, AND NOT
				// READ AGAIN: the undecided answer it keeps is never handed out as one.
				if again, err := client.CacheAuthority(t.Context(), "l1"); err == nil || jit.reads.Load() != 1 {
					t.Errorf("asked again, the job was answered %+v, err %v, after %d reads; want "+
						"could-not-tell from memory", again, err, jit.reads.Load())
				}

				return
			}

			if err != nil || a.Proven || a.JobID != "job-7" {
				t.Errorf("the job was answered %+v, err %v; want job-7, unproven, no error", a, err)
			}
		})
	}
}
