package nodeclient_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeclient"
)

// A NODE THAT CAN DO MORE WITH WORKSPACES THAN IT REGISTERED SAYS SO (#1302): a node whose
// egress host became ready after its start, its sweep finding it, registers again, and that
// registration reaches the plane carrying what it gained, beside what it had.
func TestAGainedWorkspaceCapabilityReachesThePlane(t *testing.T) {
	t.Parallel()

	const gainedVolume = int64(1) << 35

	var (
		mu   sync.Mutex
		seen []*nodeapi.WorkspaceCapability
	)

	_, c := harnessBehind(t, 5*time.Second, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/register" {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read a registration: %v", err)
				}

				var req nodeapi.RegisterRequest
				if err := json.Unmarshal(body, &req); err != nil {
					t.Errorf("decode a registration: %v", err)
				}

				mu.Lock()
				seen = append(seen, req.Workspaces)
				mu.Unlock()

				r.Body = io.NopCloser(bytes.NewReader(body))
			}

			next.ServeHTTP(w, r)
		})
	})

	var ready atomic.Bool

	compute := &fakeCompute{}
	swept := func() int {
		compute.mu.Lock()
		defer compute.mu.Unlock()

		return compute.swept
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() {
		done <- nodeclient.Run(ctx, c, compute, nodeclient.LoopOptions{
			VCPU: testNodeVCPU, Memory: testNodeMemory, Provider: config.ProviderDocker,
			GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment,
			Log: slog.New(slog.DiscardHandler), Backoff: 20 * time.Millisecond, SweepEvery: 20 * time.Millisecond,
			Workspaces: &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Builds: true},
			WorkspacesNow: func(context.Context) *nodeapi.WorkspaceCapability {
				if !ready.Load() {
					return &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Builds: true}
				}

				return &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true, VolumeBytes: gainedVolume}
			},
		})
	}()

	t.Cleanup(func() {
		cancel()

		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("the loop stopped for a reason other than shutdown: %v", err)
		}
	})

	registered := func() []*nodeapi.WorkspaceCapability {
		mu.Lock()
		defer mu.Unlock()

		return append([]*nodeapi.WorkspaceCapability(nil), seen...)
	}

	waitUntil(t, "the first registration", func() bool { return len(registered()) > 0 })

	if first := registered()[0]; first == nil || first.Runs || !first.Builds {
		t.Fatalf("the first registration said %+v, want what the node could do at its start", first)
	}

	ready.Store(true)

	// THE SIZE ITS CHECKOUTS ARE CREATED AT IS PART OF THE GAIN (#516): a node that runs workspaces
	// only once ready says it only then.
	waitUntil(t, "a registration carrying the gain", func() bool {
		for _, w := range registered() {
			if w != nil && w.Runs && w.Builds && w.VolumeBytes == gainedVolume {
				return true
			}
		}

		return false
	})

	// ONCE PER GAIN: sweeps that find nothing more register nothing more.
	after, sweeps := len(registered()), swept()

	waitUntil(t, "three more sweeps", func() bool { return swept() >= sweeps+3 })

	if got := len(registered()); got != after {
		t.Fatalf("the node registered %d more times with nothing more gained", got-after)
	}
}

// WHAT A NODE SAYS OF ITS OWN ADDRESS REACHES THE PLANE BOTH WAYS (#1509): a node whose answer went
// stale registers again saying could-not-tell, so the plane stops placing what needs a yes, and again
// saying yes once its probe answers; the word is read on its own after each sweep, never by asking the
// whole capability, and a word unchanged registers nothing.
func TestWhatANodeSaysOfItsOwnAddressReachesThePlaneBothWays(t *testing.T) {
	t.Parallel()

	var (
		mu   sync.Mutex
		seen []*nodeapi.WorkspaceCapability
	)

	_, c := harnessBehind(t, 5*time.Second, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/register" {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read a registration: %v", err)
				}

				var req nodeapi.RegisterRequest
				if err := json.Unmarshal(body, &req); err != nil {
					t.Errorf("decode a registration: %v", err)
				}

				mu.Lock()
				seen = append(seen, req.Workspaces)
				mu.Unlock()

				r.Body = io.NopCloser(bytes.NewReader(body))
			}

			next.ServeHTTP(w, r)
		})
	})

	var (
		saidMu sync.Mutex
		said   = nodeapi.OwnAddressRefused
		asked  atomic.Int32
	)

	say := func(word string) {
		saidMu.Lock()
		defer saidMu.Unlock()

		said = word
	}

	compute := &fakeCompute{}
	swept := func() int {
		compute.mu.Lock()
		defer compute.mu.Unlock()

		return compute.swept
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() {
		done <- nodeclient.Run(ctx, c, compute, nodeclient.LoopOptions{
			VCPU: testNodeVCPU, Memory: testNodeMemory, Provider: config.ProviderDocker,
			GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment,
			Log: slog.New(slog.DiscardHandler), Backoff: 20 * time.Millisecond, SweepEvery: 20 * time.Millisecond,
			Workspaces: &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true, Browsers: true,
				OwnAddress: nodeapi.OwnAddressRefused},
			WorkspacesNow: func(context.Context) *nodeapi.WorkspaceCapability {
				asked.Add(1)

				return nil
			},
			OwnAddressNow: func() string {
				saidMu.Lock()
				defer saidMu.Unlock()

				return said
			},
		})
	}()

	t.Cleanup(func() {
		cancel()

		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("the loop stopped for a reason other than shutdown: %v", err)
		}
	})

	registered := func() []*nodeapi.WorkspaceCapability {
		mu.Lock()
		defer mu.Unlock()

		return append([]*nodeapi.WorkspaceCapability(nil), seen...)
	}

	saying := func(word string) func() bool {
		return func() bool {
			got := registered()

			return len(got) > 0 && got[len(got)-1] != nil && got[len(got)-1].OwnAddress == word
		}
	}

	waitUntil(t, "the first registration", func() bool { return len(registered()) > 0 })

	// UNCHANGED: nothing more registered.
	first, sweeps := len(registered()), swept()
	waitUntil(t, "three more sweeps", func() bool { return swept() >= sweeps+3 })

	if got := len(registered()); got != first {
		t.Fatalf("the node registered %d more times with its own address's word unchanged", got-first)
	}

	say(nodeapi.OwnAddressUnlearned)
	waitUntil(t, "a registration saying could-not-tell", saying(nodeapi.OwnAddressUnlearned))

	if last := registered()[len(registered())-1]; !last.Runs || !last.Browsers {
		t.Fatalf("the registration that fell to could-not-tell said %+v, want what the node runs kept", last)
	}

	say(nodeapi.OwnAddressRefused)
	waitUntil(t, "a registration saying yes again", saying(nodeapi.OwnAddressRefused))

	if n := asked.Load(); n != 0 {
		t.Fatalf("the whole capability was asked for %d times for the own address's word alone", n)
	}
}

// waitUntil waits, within a bound, for cond.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within 10s", what)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// ONCE RUNNING WORKSPACES AND BROWSER SESSIONS ARE BOTH PUBLISHED, NOTHING IS ASKED AGAIN
// (#1302): asking can change the host's rules, and gains nothing a host's readiness gates.
// Published with one of them, the node asks, gains the other, and asks no more.
func TestACapabilityIsNotAskedForOnceEverythingItGatesIsPublished(t *testing.T) {
	t.Parallel()

	_, c := harness(t)

	compute := &fakeCompute{}

	var asked atomic.Int32

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() {
		done <- nodeclient.Run(ctx, c, compute, nodeclient.LoopOptions{
			VCPU: testNodeVCPU, Memory: testNodeMemory, Provider: config.ProviderDocker,
			GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment,
			Log: slog.New(slog.DiscardHandler), Backoff: 20 * time.Millisecond, SweepEvery: 20 * time.Millisecond,
			Workspaces: &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true},
			WorkspacesNow: func(context.Context) *nodeapi.WorkspaceCapability {
				asked.Add(1)

				return &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true, Browsers: true}
			},
		})
	}()

	t.Cleanup(func() {
		cancel()

		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("the loop stopped for a reason other than shutdown: %v", err)
		}
	})

	swept := func() int {
		compute.mu.Lock()
		defer compute.mu.Unlock()

		return compute.swept
	}

	waitUntil(t, "the capability asked for", func() bool { return asked.Load() > 0 })

	sweeps := swept()
	waitUntil(t, "five more sweeps", func() bool { return swept() >= sweeps+5 })

	if n := asked.Load(); n != 1 {
		t.Fatalf("the capability was asked for %d times, want once: published with one flag, it gains the other", n)
	}
}

// busyCompute holds each launch open until the next one has begun, or for hold if none
// does: so while work keeps arriving, a launch is in flight at every moment by construction,
// not by timing. began counts the launches begun.
type busyCompute struct {
	*fakeCompute

	hold time.Duration

	mu    sync.Mutex
	began int
	next  chan struct{}
}

func (b *busyCompute) Launch(ctx context.Context, lease *alloc.Lease, tier *nodeapi.TierSpec, job dispatch.Job) error {
	b.mu.Lock()
	b.began++
	if b.next != nil {
		close(b.next)
	}
	b.next = make(chan struct{})
	mine := b.next
	b.mu.Unlock()

	select {
	case <-mine:
	case <-time.After(b.hold):
	case <-ctx.Done():
	}

	return b.fakeCompute.Launch(ctx, lease, tier, job)
}

func (b *busyCompute) begun() int {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.began
}

// A GAIN IS REGISTERED WITHIN A BOUND ON A NODE THAT IS NEVER IDLE (#1302, #1544): work never
// stops and so no poll comes back empty and no moment has nothing in flight, and the node
// still says what it gained within GainWait and the end of what it holds, by taking no more
// work until it has, and goes on taking work after.
func TestAGainIsRegisteredWithinABoundOnANodeThatIsNeverIdle(t *testing.T) {
	t.Parallel()

	var (
		mu   sync.Mutex
		seen []*nodeapi.WorkspaceCapability
	)

	p, c := harnessBehind(t, 30*time.Second, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/register" {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read a registration: %v", err)
				}

				var req nodeapi.RegisterRequest
				if err := json.Unmarshal(body, &req); err != nil {
					t.Errorf("decode a registration: %v", err)
				}

				mu.Lock()
				seen = append(seen, req.Workspaces)
				mu.Unlock()

				r.Body = io.NopCloser(bytes.NewReader(body))
			}

			next.ServeHTTP(w, r)
		})
	})

	compute := &busyCompute{fakeCompute: &fakeCompute{}, hold: 120 * time.Millisecond}

	var ready atomic.Bool

	ctx, cancel := context.WithCancel(t.Context())

	var work sync.WaitGroup

	done := make(chan error, 1)

	go func() {
		done <- nodeclient.Run(ctx, c, compute, nodeclient.LoopOptions{
			VCPU: testNodeVCPU, Memory: testNodeMemory, Provider: config.ProviderDocker,
			GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment,
			Log: slog.New(slog.DiscardHandler), Backoff: 20 * time.Millisecond, SweepEvery: 20 * time.Millisecond,
			LaunchConcurrency: 4, GainWait: 300 * time.Millisecond,
			Workspaces: &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Builds: true},
			WorkspacesNow: func(context.Context) *nodeapi.WorkspaceCapability {
				if !ready.Load() {
					return &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Builds: true}
				}

				return &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true}
			},
		})
	}()

	t.Cleanup(func() {
		cancel()
		work.Wait()

		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("the loop stopped for a reason other than shutdown: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the loop did not stop within 10s of its cancellation")
		}
	})

	waitUntil(t, "the node's registration", func() bool { return len(p.Nodes()) == 1 })

	// WORK THAT NEVER STOPS: a launch every 30 ms, each held until the next has begun, so one
	// is always in flight and every poll carries one.
	work.Go(func() {
		for i := 0; ctx.Err() == nil; i++ {
			work.Go(func() {
				// LOGGED, NOT FAILED: a launch dispatched across the re-registration may be
				// answered with an error, and this test is about the gain, not the work.
				if err := p.NewRunner().Launch(ctx, testLease(1000+i),
					dispatch.Job{RequestID: int64(1000 + i)}); err != nil && ctx.Err() == nil {
					t.Logf("launch %d: %v", i, err)
				}
			})

			select {
			case <-ctx.Done():
			case <-time.After(30 * time.Millisecond):
			}
		}
	})

	waitUntil(t, "the work under way", func() bool {
		began := compute.begun()

		return began >= 3
	})

	registered := func() []*nodeapi.WorkspaceCapability {
		mu.Lock()
		defer mu.Unlock()

		return append([]*nodeapi.WorkspaceCapability(nil), seen...)
	}

	ready.Store(true)
	gainedAt := time.Now()

	waitUntil(t, "a registration carrying the gain", func() bool {
		for _, w := range registered() {
			if w != nil && w.Runs {
				return true
			}
		}

		return false
	})

	// NOT BEFORE GainWait: the node was never idle, so only the bound let the gain through,
	// and it did not stop taking work at once. (The upper bound is waitUntil's.)
	if took := time.Since(gainedAt); took < 300*time.Millisecond {
		t.Fatalf("the gain was registered %v after it was found, before GainWait, on a node never idle", took)
	}

	// AND IT GOES ON TAKING WORK.
	before := compute.begun()
	waitUntil(t, "more launches after the gain was registered", func() bool {
		began := compute.begun()

		return began >= before+3
	})
}

// A TEND OR A SWEEP KEEPS NO GAIN WAITING (#1302, #1544): on a node whose destroys run beside
// its loop, the plane's maintenance every thirty seconds runs in the destroys' line, and a
// gain registers once no launch is in flight and no destroy held, long before GainWait.
func TestAMaintenanceTurnKeepsNoGainWaiting(t *testing.T) {
	t.Parallel()

	var (
		mu   sync.Mutex
		seen []*nodeapi.WorkspaceCapability
	)

	p, c := harnessBehind(t, 30*time.Second, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/register" {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read a registration: %v", err)
				}

				var req nodeapi.RegisterRequest
				if err := json.Unmarshal(body, &req); err != nil {
					t.Errorf("decode a registration: %v", err)
				}

				mu.Lock()
				seen = append(seen, req.Workspaces)
				mu.Unlock()

				r.Body = io.NopCloser(bytes.NewReader(body))
			}

			next.ServeHTTP(w, r)
		})
	})

	var ready atomic.Bool

	ctx, cancel := context.WithCancel(t.Context())

	var work sync.WaitGroup

	done := make(chan error, 1)

	go func() {
		done <- nodeclient.Run(ctx, c, &fakeCompute{}, nodeclient.LoopOptions{
			VCPU: testNodeVCPU, Memory: testNodeMemory, Provider: config.ProviderDocker,
			GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment,
			Log: slog.New(slog.DiscardHandler), Backoff: 20 * time.Millisecond, SweepEvery: 20 * time.Millisecond,
			LaunchConcurrency: 4, GainWait: time.Hour,
			Workspaces: &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Builds: true},
			WorkspacesNow: func(context.Context) *nodeapi.WorkspaceCapability {
				if !ready.Load() {
					return &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Builds: true}
				}

				return &nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true}
			},
		})
	}()

	t.Cleanup(func() {
		cancel()
		work.Wait()

		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("the loop stopped for a reason other than shutdown: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the loop did not stop within 10s of its cancellation")
		}
	})

	waitUntil(t, "the node's registration", func() bool { return len(p.Nodes()) == 1 })

	// MAINTENANCE THAT NEVER STOPS: a tend or a sweep every 10 ms, so every poll carries one.
	work.Go(func() {
		for i := 0; ctx.Err() == nil; i++ {
			var err error
			if i%2 == 0 {
				err = p.NewRunner().Tend(ctx)
			} else {
				err = p.NewRunner().Sweep(ctx)
			}
			if err != nil && ctx.Err() == nil {
				t.Logf("maintenance %d: %v", i, err)
			}

			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Millisecond):
			}
		}
	})

	ready.Store(true)

	// WITHIN waitUntil's ten seconds, an hour's GainWait away.
	waitUntil(t, "a registration carrying the gain", func() bool {
		mu.Lock()
		defer mu.Unlock()

		for _, w := range seen {
			if w != nil && w.Runs {
				return true
			}
		}

		return false
	})
}
