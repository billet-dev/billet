package nodeplane_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	billetnode "github.com/billet-dev/billet/internal/node"
	"github.com/billet-dev/billet/internal/nodeplane"
)

func (f *fakeStore) RecordRunnerEnd(_ context.Context, leaseID, cause string, runnerID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.ends == nil {
		f.ends = map[string]alloc.RunnerEnd{}
	}
	f.ends[leaseID] = alloc.RunnerEnd{Cause: cause, RunnerID: runnerID, At: time.Now()}

	return nil
}

func (f *fakeStore) RunnerEndOf(_ context.Context, leaseID string) (alloc.RunnerEnd, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.ends[leaseID], f.endErr
}

// A HOST IS TOLD ITS ADOPTED MACHINE'S RUNNER IS OVER only on the ledger's proof (#2665), across the
// real wire: each case breaks one thing of the first, which is over.
func TestAHostIsToldARunnerIsOverOnlyOnProof(t *testing.T) {
	t.Parallel()

	const (
		over    = billetnode.RunnerEndCompleted
		unknown = billetnode.RunnerEndUnknown
	)

	for name, tc := range map[string]struct {
		change func(s *fakeStore, j *returnedJIT, tier *config.Tier)
		want   billetnode.RunnerEnd
		// refused is that the question fails rather than being answered.
		refused bool
		// unasked is that GitHub is not asked.
		unasked bool
	}{
		"a completion named it, and GitHub lists it no more": {
			change: func(*fakeStore, *returnedJIT, *config.Tier) {}, want: over,
		},
		"a completion named it, and GitHub lists it idle": {
			change: func(_ *fakeStore, j *returnedJIT, _ *config.Tier) {
				j.recovery = nodeplane.JITRunnerRecovery{RunnerID: 91, Present: true}
			}, want: over,
		},
		"GitHub removed it": {
			change: func(s *fakeStore, _ *returnedJIT, _ *config.Tier) {
				s.ends["l1"] = alloc.RunnerEnd{Cause: alloc.RunnerRemoved, RunnerID: 91, At: time.Now()}
			}, want: billetnode.RunnerEndRemoved,
		},
		"GitHub says it is busy": {
			change: func(_ *fakeStore, j *returnedJIT, _ *config.Tier) {
				j.recovery = nodeplane.JITRunnerRecovery{RunnerID: 91, Present: true, Busy: true}
			}, want: unknown,
		},
		"no proof, though GitHub lists no such runner and the lease is deregistered": {
			change: func(s *fakeStore, _ *returnedJIT, _ *config.Tier) {
				delete(s.ends, "l1")
				s.deregistered = []string{"l1"}
			}, want: unknown, unasked: true,
		},
		"a cause this billet does not know": {
			change: func(s *fakeStore, _ *returnedJIT, _ *config.Tier) {
				s.ends["l1"] = alloc.RunnerEnd{Cause: "retired", RunnerID: 91}
			}, want: unknown, unasked: true,
		},
		"another runner under its name than the proof's": {
			change: func(s *fakeStore, j *returnedJIT, _ *config.Tier) {
				s.pool = nil
				j.recovery = nodeplane.JITRunnerRecovery{RunnerID: 92, Present: true}
			}, want: unknown,
		},
		"another runner under its name than its row's": {
			change: func(s *fakeStore, j *returnedJIT, _ *config.Tier) {
				s.ends["l1"] = alloc.RunnerEnd{Cause: alloc.RunnerCompleted, At: time.Now()}
				j.recovery = nodeplane.JITRunnerRecovery{RunnerID: 92, Present: true}
			}, want: unknown,
		},
		"GitHub did not answer": {
			change: func(_ *fakeStore, j *returnedJIT, _ *config.Tier) {
				j.recoverErr = errors.New("github unavailable")
			}, want: unknown,
		},
		"its row has it running a job, and the proof is a removal": {
			change: func(s *fakeStore, _ *returnedJIT, _ *config.Tier) {
				s.ends["l1"] = alloc.RunnerEnd{Cause: alloc.RunnerRemoved, RunnerID: 91}
				s.pool["billet-l1"] = alloc.PoolRunner{LeaseID: "l1", RunnerID: 91, RunnerName: "billet-l1",
					Status: alloc.PoolRunnerBusy, JobID: "job-1"}
			}, want: unknown,
		},
		"its row still has the job its completion ended": {
			change: func(s *fakeStore, _ *returnedJIT, _ *config.Tier) {
				s.pool["billet-l1"] = alloc.PoolRunner{LeaseID: "l1", RunnerID: 91, RunnerName: "billet-l1",
					Status: alloc.PoolRunnerBusy, JobID: "job-1"}
			}, want: over,
		},
		"its machine is held": {
			change: func(s *fakeStore, _ *returnedJIT, _ *config.Tier) {
				s.hold = &alloc.LeaseHold{LeaseID: "l1", Until: time.Now().Add(time.Hour)}
			}, want: unknown,
		},
		"its hold is past its bound": {
			change: func(s *fakeStore, _ *returnedJIT, _ *config.Tier) {
				s.hold = &alloc.LeaseHold{LeaseID: "l1", Until: time.Now().Add(-time.Second)}
			}, want: over,
		},
		"its hold ended": {
			change: func(s *fakeStore, _ *returnedJIT, _ *config.Tier) {
				s.hold = &alloc.LeaseHold{LeaseID: "l1", Until: time.Now().Add(time.Hour), EndedAt: time.Now()}
			}, want: over,
		},
		"its hold could not be read": {
			change: func(s *fakeStore, _ *returnedJIT, _ *config.Tier) {
				s.holdErr = errors.New("the ledger did not answer")
			}, want: unknown, refused: true, unasked: true,
		},
		"its tier holds failed jobs and may be about to": {
			change: func(_ *fakeStore, _ *returnedJIT, tier *config.Tier) {
				tier.Debug = &config.TierDebug{HoldOnFailure: "5m"}
			}, want: unknown,
		},
		"its tier holds failed jobs and did not hold this one": {
			change: func(s *fakeStore, _ *returnedJIT, tier *config.Tier) {
				tier.Debug = &config.TierDebug{HoldOnFailure: "5m"}
				s.ends["l1"] = alloc.RunnerEnd{Cause: alloc.RunnerCompleted, RunnerID: 91,
					At: time.Now().Add(-11 * time.Minute)}
			}, want: over,
		},
		"its tier holds failed jobs and it never had one": {
			change: func(s *fakeStore, _ *returnedJIT, tier *config.Tier) {
				tier.Debug = &config.TierDebug{HoldOnFailure: "5m"}
				s.ends["l1"] = alloc.RunnerEnd{Cause: alloc.RunnerRemoved, RunnerID: 91, At: time.Now()}
			}, want: billetnode.RunnerEndRemoved,
		},
		"the proof could not be read": {
			change: func(s *fakeStore, _ *returnedJIT, _ *config.Tier) {
				s.endErr = errors.New("the ledger did not answer")
			}, want: unknown, refused: true, unasked: true,
		},
		// A CALL OUT OF TIME IS ANSWERED WITH AN EMPTY 200, which is no answer.
		"the ledger ran out of time": {
			change: func(s *fakeStore, _ *returnedJIT, _ *config.Tier) {
				s.endErr = context.DeadlineExceeded
			}, want: unknown, unasked: true,
		},
		"the lease is another node's": {
			change: func(s *fakeStore, _ *returnedJIT, _ *config.Tier) { s.lease.Node = "n2" },
			want:   unknown, refused: true, unasked: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tier := config.Tier{Label: "billet-2vcpu", Provider: config.ProviderDocker,
				GuestOS: config.GuestLinux, VCPU: 2, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64"}
			store := &fakeStore{
				lease: &alloc.Lease{ID: "l1", Tier: tier.Label, Node: "n1", Epoch: 1, RequestID: 7,
					Phase: alloc.PhaseCustody},
				launched: map[string]bool{"l1": true},
				pool: map[string]alloc.PoolRunner{"billet-l1": {LeaseID: "l1", Tier: tier.Label,
					LaunchRequestID: 7, RunnerID: 91, RunnerName: "billet-l1", Status: alloc.PoolRunnerRetiring}},
				ends: map[string]alloc.RunnerEnd{
					"l1": {Cause: alloc.RunnerCompleted, RunnerID: 91, At: time.Now()},
				},
			}
			jit := &returnedJIT{}
			tc.change(store, jit, &tier)

			log := slog.New(slog.DiscardHandler)
			p := nodeplane.New(log, deployment, time.Minute, nodeplane.WithTierCatalog([]config.Tier{tier}))
			srv := httptest.NewServer(nodeplane.Handler(log, p, store, jit))
			t.Cleanup(srv.Close)

			got, err := dial(t, srv.URL).RunnerEnded(t.Context(), "l1")
			if got != tc.want || (err != nil) != tc.refused {
				t.Errorf("RunnerEnded = %q, %v; want %q, refused %t", got, err, tc.want, tc.refused)
			}

			if asked := len(jit.recovered) > 0; asked == tc.unasked {
				t.Errorf("GitHub asked about %v, want asked %t", jit.recovered, !tc.unasked)
			}

			if len(jit.removed) != 0 || len(store.retired) != 0 {
				t.Errorf("a question removed %v and retired %v", jit.removed, store.retired)
			}
		})
	}
}

// A NODE'S REMOVAL IS PROOF ONLY WHERE GITHUB ACCEPTED IT: a runner it did not list was asked to be
// deleted by nobody.
func TestANodesRemovalIsRecordedOnlyWhereGitHubAcceptedIt(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		removed int64
		want    alloc.RunnerEnd
	}{
		"accepted":   {91, alloc.RunnerEnd{Cause: alloc.RunnerRemoved, RunnerID: 91}},
		"not listed": {0, alloc.RunnerEnd{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store := &fakeStore{
				lease:    &alloc.Lease{ID: "l1", Tier: "billet-2vcpu", Node: "n1", Epoch: 1, RequestID: 7},
				launched: map[string]bool{"l1": true},
				pool: map[string]alloc.PoolRunner{"billet-l1": {LeaseID: "l1", Tier: "billet-2vcpu",
					LaunchRequestID: 7, RunnerID: 91, RunnerName: "billet-l1", Status: alloc.PoolRunnerIdle}},
			}
			log := slog.New(slog.DiscardHandler)
			p := nodeplane.New(log, deployment, time.Minute)
			srv := httptest.NewServer(nodeplane.Handler(log, p, store, &returnedJIT{removedID: tc.removed}))
			t.Cleanup(srv.Close)

			if err := dial(t, srv.URL).EnsureRunnerRemoved(t.Context(), "l1"); err != nil {
				t.Fatalf("EnsureRunnerRemoved: %v", err)
			}

			got, err := store.RunnerEndOf(t.Context(), "l1")
			if err != nil {
				t.Fatalf("RunnerEndOf: %v", err)
			}

			got.At = time.Time{}
			if got != tc.want {
				t.Errorf("recorded %+v, want %+v", got, tc.want)
			}

			if len(store.deregistered) != 1 {
				t.Errorf("deregistered %v, want the lease either way", store.deregistered)
			}
		})
	}
}
