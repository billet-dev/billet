package nodeclient_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeclient"
	"github.com/billet-dev/billet/internal/nodeending"
)

const (
	custodyRoute = "/v1/nodes/n1/custody"
	pollRoute    = "/v1/nodes/n1/poll"
)

func registerClient(t *testing.T, c *nodeclient.Client) {
	t.Helper()

	if err := c.Register(t.Context(), nodeclient.Registration{
		Provider: config.ProviderDocker, GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment,
		VCPU: testNodeVCPU, Memory: testNodeMemory,
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
}

func twoControllers(t *testing.T) (*controller, *controller, *nodeclient.Client) {
	t.Helper()

	a, b := newController(t), newController(t)

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Targets: []nodeclient.Target{
		{Base: a.srv.URL}, {Base: b.srv.URL},
	}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	registerClient(t, c)

	return a, b, c
}

func goAway(a *controller) {
	a.srv.CloseClientConnections()
	a.srv.Close()
}

// A SUPERSEDED PROCESS FOLLOWS THE DEPLOYMENT WITHOUT TAKING THE NAME. It passes over
// the controller that went to the one that answers, and its lease calls go there from
// then on, and it never registers: a registration would take the name back from the
// process that holds it.
func TestACustodyClaimFollowsTheControllerThatAnswersWithoutRegistering(t *testing.T) {
	t.Parallel()

	a, b, c := twoControllers(t)

	wire := c.WireVersion()

	goAway(a)

	if _, err := c.ClaimCustody(t.Context(), []string{"l1"}); err != nil {
		t.Fatalf("ClaimCustody: %v", err)
	}

	if got := c.Endpoint().String(); got != endpointOf(t, b.srv.URL) {
		t.Fatalf("the process is on %s, want B", got)
	}

	if n := b.sent(custodyRoute); n != 1 {
		t.Fatalf("B was asked %d times", n)
	}

	if n := b.sent("/v1/register"); n != 0 {
		t.Fatalf("a superseded process registered with B %d times", n)
	}

	if got := c.WireVersion(); got != wire {
		t.Fatalf("a controller speaking the same moved the wire from %d to %d", wire, got)
	}

	const heartbeat = "/v1/nodes/n1/leases/l1/heartbeat"

	if err := c.Heartbeat(t.Context(), "l1", 1); err == nil {
		t.Log("B answered the heartbeat")
	}

	if n := b.sent(heartbeat); n != 1 {
		t.Fatalf("the next lease call reached B %d times, want once", n)
	}
}

// AN ANSWER THAT IS NOT SUCCESS IS THAT CONTROLLER'S WORD, and only silence moves on.
// A refusal from B leaves the process on A, and A's refusal is not passed over to ask
// B: a controller that answered is the one serving.
func TestACustodyClaimMovesOnlyOnSilenceAndOnSuccess(t *testing.T) {
	t.Parallel()

	t.Run("the next controller refuses", func(t *testing.T) {
		t.Parallel()

		a, b, c := twoControllers(t)

		b.mu.Lock()
		b.unavailable = func(path string, _ int) bool { return path == custodyRoute }
		b.mu.Unlock()

		goAway(a)

		_, err := c.ClaimCustody(t.Context(), []string{"l1"})
		if err == nil || nodeclient.IsNoAnswerForTest(err) || !strings.Contains(err.Error(), "503") {
			t.Fatalf("ClaimCustody = %v, want B's refusal", err)
		}

		if n := b.sent(custodyRoute); n != 1 {
			t.Fatalf("B was asked %d times", n)
		}

		if got := c.Endpoint().String(); got != endpointOf(t, a.srv.URL) {
			t.Fatalf("a refused claim moved the process to %s", got)
		}
	})

	t.Run("the first controller refuses", func(t *testing.T) {
		t.Parallel()

		a, b, c := twoControllers(t)

		a.mu.Lock()
		a.unavailable = func(path string, _ int) bool { return path == custodyRoute }
		a.mu.Unlock()

		_, err := c.ClaimCustody(t.Context(), []string{"l1"})
		if err == nil || nodeclient.IsNoAnswerForTest(err) || !strings.Contains(err.Error(), "503") {
			t.Fatalf("ClaimCustody = %v, want A's refusal", err)
		}

		if n := b.sent(custodyRoute); n != 0 {
			t.Fatalf("a claim A answered went on to B %d times", n)
		}
	})

	t.Run("nobody answers", func(t *testing.T) {
		t.Parallel()

		a, b, c := twoControllers(t)

		goAway(a)
		goAway(b)

		if _, err := c.ClaimCustody(t.Context(), []string{"l1"}); !nodeclient.IsNoAnswerForTest(err) {
			t.Fatalf("ClaimCustody = %v, want no answer", err)
		}

		if got := c.Endpoint().String(); got != endpointOf(t, a.srv.URL) {
			t.Fatalf("an unanswered claim moved the process to %s", got)
		}
	})
}

// MORE THAN ONE CLAIM TAKES ARE NAMED OVER SEVERAL, each of which the route accepts: a
// claim refused whole would never reach a new controller.
func TestAProcessHoldingMoreThanOneClaimTakesNamesThemAll(t *testing.T) {
	t.Parallel()

	a := newController(t)

	var heard claimsHeard

	a.mu.Lock()
	a.respond = heard.respond
	a.mu.Unlock()

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	leases := make([]string, nodeapi.MaxCustodyClaim+1)
	for i := range leases {
		leases[i] = "l" + strconv.Itoa(i)
	}

	held, err := c.ClaimCustody(t.Context(), leases)
	if err != nil {
		t.Fatalf("ClaimCustody: %v", err)
	}

	if !slices.Equal(held, leases) {
		t.Fatalf("the answers hold %d leases, want all %d", len(held), len(leases))
	}

	heard.mu.Lock()
	defer heard.mu.Unlock()

	if len(heard.named) != 2 || len(heard.named[0]) != nodeapi.MaxCustodyClaim || len(heard.named[1]) != 1 {
		t.Fatalf("the claims named %d groups", len(heard.named))
	}
}

// A CLAIM STARTS FROM THE CONTROLLER IT LAST REACHED, and goes round from there: asking
// the first one named each time would hold every claim behind a controller that has gone.
func TestACustodyClaimStartsFromTheControllerItLastReached(t *testing.T) {
	t.Parallel()

	a, b, c := twoControllers(t)

	silent := func(path string, _ int) bool { return path == custodyRoute }

	a.mu.Lock()
	a.drop = silent
	a.mu.Unlock()

	if _, err := c.ClaimCustody(t.Context(), []string{"l1"}); err != nil {
		t.Fatalf("the claim that passes over A: %v", err)
	}

	asked := a.sent(custodyRoute)

	a.mu.Lock()
	a.drop = nil
	a.mu.Unlock()

	if _, err := c.ClaimCustody(t.Context(), []string{"l1"}); err != nil {
		t.Fatalf("the next claim: %v", err)
	}

	if n := a.sent(custodyRoute); n != asked {
		t.Fatalf("a claim from B asked A %d more times", n-asked)
	}

	if n := b.sent(custodyRoute); n != 2 {
		t.Fatalf("B was asked %d times, want both", n)
	}

	// AND ROUND AGAIN, past the last one named.
	b.mu.Lock()
	b.drop = silent
	b.mu.Unlock()

	if _, err := c.ClaimCustody(t.Context(), []string{"l1"}); err != nil {
		t.Fatalf("the claim that passes over B: %v", err)
	}

	if got := c.Endpoint().String(); got != endpointOf(t, a.srv.URL) {
		t.Fatalf("the process is on %s, want A", got)
	}
}

// A CLAIM IS SENT WHATEVER WAS NEGOTIATED. That was with another controller: one that
// was older when this process registered may have been upgraded since, and this process
// cannot register to learn so. An older plane's bare 404 is a failed claim and no more.
func TestACustodyClaimIsSentWhateverWasNegotiated(t *testing.T) {
	t.Parallel()

	for _, wire := range []int{nodeapi.MinVersion, nodeapi.VersionCustodyClaim, 0} {
		a := newController(t)

		c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		nodeclient.SetWireForTest(c, wire)

		if _, err := c.ClaimCustody(t.Context(), []string{"l1"}); err != nil {
			t.Fatalf("wire %d: ClaimCustody = %v", wire, err)
		}

		if n := a.sent(custodyRoute); n != 1 {
			t.Fatalf("wire %d: the claim was sent %d times", wire, n)
		}

		if got := c.WireVersion(); got != nodeapi.Version {
			t.Fatalf("wire %d: the answer left the wire at %d", wire, got)
		}
	}
}

// AN OLDER PLANE ANSWERS A BARE 404, with no body the client can read: that is a claim
// that failed, not silence and not "unregistered", so the process stays on this
// controller and keeps the wire it has.
func TestAnOlderPlanesAnswerToAClaimChangesNothing(t *testing.T) {
	t.Parallel()

	a, b, c := twoControllers(t)

	a.mu.Lock()
	a.respond = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != custodyRoute {
			return false
		}

		http.NotFound(w, r)

		return true
	}
	a.mu.Unlock()

	wire := c.WireVersion()

	_, err := c.ClaimCustody(t.Context(), []string{"l1"})
	if err == nil || nodeclient.IsNoAnswerForTest(err) || errors.Is(err, nodeclient.ErrUnregistered) {
		t.Fatalf("ClaimCustody = %v, want a refusal that is neither silence nor unregistered", err)
	}

	if got := c.WireVersion(); got != wire {
		t.Fatalf("the wire moved from %d to %d", wire, got)
	}

	if n := b.sent(custodyRoute); n != 0 {
		t.Fatalf("an answer from A went on to B %d times", n)
	}
}

// THE WIRE MOVES WITH THE CONTROLLER. The process reached this one without registering,
// so the claim's answer is the only thing that can say what it speaks: what it sends a
// controller older than the last is held to that controller's version, and an
// "unregistered" answer's clearing of the wire does not stay for the rest of the wait.
func TestACustodyClaimSettlesTheWireWithTheControllerThatAnswered(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		before, plane int
		want          int
	}{
		{"an older controller", nodeapi.Version, nodeapi.VersionCustodyClaim, nodeapi.VersionCustodyClaim},
		{"a newer controller", nodeapi.VersionCustodyClaim, nodeapi.Version + 5, nodeapi.Version},
		{"a wire an answer cleared", 0, nodeapi.Version, nodeapi.Version},
		{"an answer that does not say", nodeapi.VersionCustodyClaim, 0, nodeapi.VersionCustodyClaim},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a := newController(t)

			a.mu.Lock()
			a.respond = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != custodyRoute {
					return false
				}

				w.Header().Set("Content-Type", "application/json")

				_ = json.NewEncoder(w).Encode(nodeapi.ClaimCustodyResponse{Version: tc.plane}) //nolint:errcheck // the test's own server

				return true
			}
			a.mu.Unlock()

			c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			nodeclient.SetWireForTest(c, tc.before)

			if _, err := c.ClaimCustody(t.Context(), []string{"l1"}); err != nil {
				t.Fatalf("ClaimCustody: %v", err)
			}

			if got := c.WireVersion(); got != tc.want {
				t.Fatalf("the wire is %d, want %d", got, tc.want)
			}
		})
	}
}

// followingCompute holds leases a superseded process can claim.
type followingCompute struct {
	*askingCompute

	leases []string
	// proves is its answer to whether it may claim what an earlier process of its host was given.
	proves bool
}

func (f *followingCompute) CustodyLeases() []string { return slices.Clone(f.leases) }

func (f *followingCompute) ClaimsPredecessors() bool { return f.proves }

func newFollowingCompute(c *nodeclient.Client) *followingCompute {
	return &followingCompute{
		askingCompute: &askingCompute{fakeCompute: &fakeCompute{holding: true}, c: c},
		leases:        []string{"l1"},
	}
}

// claimsHeard answers every claim and keeps what each one named.
type claimsHeard struct {
	mu    sync.Mutex
	named [][]string
}

func (h *claimsHeard) respond(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != custodyRoute {
		return false
	}

	var req nodeapi.ClaimCustodyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)

		return true
	}

	h.mu.Lock()
	h.named = append(h.named, req.LeaseIDs)
	h.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(nodeapi.ClaimCustodyResponse{Version: nodeapi.Version, Held: req.LeaseIDs}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}

	return true
}

func (h *claimsHeard) first() []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	if len(h.named) == 0 {
		return nil
	}

	return h.named[0]
}

// EVERY WAY A PROCESS LEARNS IT IS SUPERSEDED FOLLOWS ITS CUSTODY. A recovery or a poll in
// the ordinary loop, a recovery before a stop's drain, a poll during the drain and a
// registration during the drain each leave it waiting for what it holds, and that wait
// has to say so to whichever controller serves: one path missed is a process a new
// controller refuses its own leases.
//
// SERIAL, because the controllers' seam and the loop's hooks are the same as those of
// the drain tests beside it, and each case waits on a real loop.
func TestEveryWayOfBeingSupersededFollowsCustody(t *testing.T) {
	const (
		launched = "/v1/nodes/n1/launched"
		register = "/v1/register"
	)

	for _, tc := range []struct {
		name string
		// when is the moment it hears it: the path answers superseded once armed.
		when string
		// armed runs once the process has registered, and arms it.
		armed func(t *testing.T, a *controller, cancel func(), arm func())
		// stopping is whether Run answers the supersession rather than a stop.
		superseded bool
	}{
		{
			name: "a poll in the ordinary loop", when: pollRoute, superseded: true,
			armed: func(_ *testing.T, _ *controller, _ func(), arm func()) { arm() },
		},
		{
			name: "a recovery before the drain", when: launched,
			armed: func(t *testing.T, a *controller, cancel func(), arm func()) {
				t.Helper()

				// THE ORDINARY LOOP'S RECOVERY FAILS UNTIL THE STOP, whose own recovery is
				// the one superseded, which the controller says before it says anything else.
				waitFor(t, func() bool { return a.sent(launched) >= 2 })
				cancel()
				arm()
			},
		},
		{
			name: "a poll during the drain", when: pollRoute,
			armed: func(t *testing.T, a *controller, cancel func(), arm func()) {
				t.Helper()
				waitFor(t, func() bool { return a.sent(pollRoute) >= 1 })
				cancel()
				arm()
			},
		},
		{
			name: "a registration during the drain", when: register,
			armed: func(t *testing.T, a *controller, cancel func(), arm func()) {
				t.Helper()
				waitFor(t, func() bool { return a.sent(pollRoute) >= 1 })
				cancel()
				arm()
				a.plane.ForgetForTest("n1")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newController(t)

			var (
				armed atomic.Bool
				heard claimsHeard
			)

			a.mu.Lock()
			a.respond = heard.respond
			a.supersede = func(path string, _ int) bool { return path == tc.when && armed.Load() }
			a.mu.Unlock()

			c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			compute := newFollowingCompute(c)

			if tc.when == launched {
				a.mu.Lock()
				a.unavailable = func(path string, _ int) bool { return path == launched }
				a.mu.Unlock()
			}

			cancel, done, _ := runDraining(t, c, compute)

			waitFor(t, func() bool { return a.sent(register) >= 1 })
			tc.armed(t, a, cancel, func() { armed.Store(true) })

			waitFor(t, func() bool { return slices.Equal(heard.first(), []string{"l1"}) })

			if n := compute.supersededCount(); n != 1 {
				t.Fatalf("what runs here was handed to custody %d times, want once", n)
			}

			compute.setHolding(false)

			select {
			case err := <-done:
				if tc.superseded && !errors.Is(err, nodeclient.ErrSuperseded) {
					t.Fatalf("the process ended with %v", err)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("the process did not stop once it held nothing")
			}
		})
	}
}

// A RECOVERY THAT HEARS IT WAS SUPERSEDED DOES NOT GO ROUND AGAIN. Another process
// registered while this one was recovering, and treating that as an outage registers
// again, which takes the name back from the process that holds it, and that process
// then does the same. What it recovered before hearing is still answered, so Ready is
// called for the wait, as a stop's drain calls it.
func TestARecoverySupersededInTheOrdinaryLoopNeverRegistersAgain(t *testing.T) {
	a := newController(t)

	const launched = "/v1/nodes/n1/launched"

	var heard claimsHeard

	a.mu.Lock()
	a.respond = heard.respond
	a.supersede = func(path string, _ int) bool { return path == launched }
	a.mu.Unlock()

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	compute := newFollowingCompute(c)

	var ready atomic.Bool

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)

	var running sync.WaitGroup

	running.Go(func() {
		done <- nodeclient.Run(ctx, c, compute, nodeclient.LoopOptions{
			VCPU: testNodeVCPU, Memory: testNodeMemory, Provider: config.ProviderDocker, Deployment: deployment,
			Log: slog.New(slog.DiscardHandler), Backoff: 20 * time.Millisecond, SweepEvery: 10 * time.Millisecond,
			DrainTimeout: time.Hour, Ready: func() { ready.Store(true) },
		})
	})
	t.Cleanup(func() {
		cancel()
		running.Wait()
	})

	waitFor(t, func() bool { return len(heard.first()) > 0 })

	if !ready.Load() {
		t.Fatal("the wait for what it recovered began with its guests unanswered")
	}

	if n := a.sent("/v1/register"); n != 1 {
		t.Fatalf("the process registered %d times, want once", n)
	}

	if n := a.sent(launched); n != 1 {
		t.Fatalf("the process asked %d times after it heard, want once", n)
	}

	compute.setHolding(false)

	select {
	case err := <-done:
		if !errors.Is(err, nodeclient.ErrSuperseded) {
			t.Fatalf("the process ended with %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the process did not stop once it held nothing")
	}
}

// A PROCESS NOBODY SUPERSEDED CLAIMS NOTHING. Its drain's completions still come to
// it, and what it holds is the plane's record already; a claim from it would be noise
// on every stop.
func TestADrainNobodySupersededClaimsNothing(t *testing.T) {
	a := newController(t)

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	compute := newFollowingCompute(c)

	cancel, done, endings := runDraining(t, c, compute)

	waitFor(t, func() bool { return a.sent(pollRoute) >= 1 })
	cancel()

	// A FEW OF ITS OWN POLLS INTO THE DRAIN, which a claim on the drain's cadence would
	// have come well within.
	polled := a.sent(pollRoute)
	waitFor(t, func() bool { return a.sent(pollRoute) >= polled+3 })

	if n := a.sent(custodyRoute); n != 0 {
		t.Fatalf("a process nobody superseded claimed %d times", n)
	}

	compute.setHolding(false)

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the drain did not end once nothing was held")
	}

	if got := endings(); slices.Contains(got, nodeending.Superseded) {
		t.Fatalf("the stop recorded %v", got)
	}
}

// A CLAIM THAT FAILS DOES NOT END THE WAIT, and one that worked is asked again: the
// controller that answers today is not the one that may answer tomorrow.
func TestASupersededProcessGoesOnClaimingUntilItHoldsNothing(t *testing.T) {
	a := newController(t)

	var failing atomic.Bool

	failing.Store(true)

	a.mu.Lock()
	a.supersede = func(path string, _ int) bool { return path == pollRoute }
	a.unavailable = func(path string, _ int) bool { return path == custodyRoute && failing.Load() }
	a.mu.Unlock()

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	compute := newFollowingCompute(c)

	_, done, _ := runDraining(t, c, compute)

	waitFor(t, func() bool { return a.sent(custodyRoute) >= 3 })

	failing.Store(false)

	sent := a.sent(custodyRoute)
	waitFor(t, func() bool { return a.sent(custodyRoute) >= sent+3 })

	select {
	case err := <-done:
		t.Fatalf("the process stopped with %v while it still held compute", err)
	default:
	}

	compute.setHolding(false)

	select {
	case err := <-done:
		if !errors.Is(err, nodeclient.ErrSuperseded) {
			t.Fatalf("the process ended with %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the process did not stop once it held nothing")
	}
}

// pausedFollower holds a process inside asking what it holds.
type pausedFollower struct {
	*followingCompute

	entered, gate chan struct{}
	once          sync.Once
}

func (g *pausedFollower) CustodyLeases() []string {
	g.once.Do(func() { close(g.entered) })
	<-g.gate

	return g.followingCompute.CustodyLeases()
}

// THE FOLLOWING IS JOINED, from a superseded loop and from a stop's drain: Run does not
// return with a claim still to be sent, which would be a process that has stopped still
// speaking for what it held.
func TestRunJoinsTheFollowingOfCustody(t *testing.T) {
	const launched = "/v1/nodes/n1/launched"

	for _, tc := range []struct {
		name string
		// stage leads to the supersession, with the running stop's cancel.
		before func(a *controller, stopped *atomic.Bool)
		stage  func(t *testing.T, a *controller, cancel func(), stopped *atomic.Bool)
	}{
		{
			name: "a superseded loop",
			before: func(a *controller, _ *atomic.Bool) {
				a.supersede = func(path string, _ int) bool { return path == pollRoute }
			},
			stage: func(*testing.T, *controller, func(), *atomic.Bool) {},
		},
		{
			name: "a stop's drain",
			before: func(a *controller, stopped *atomic.Bool) {
				a.unavailable = func(path string, _ int) bool { return path == launched }
				a.supersede = func(path string, _ int) bool { return path == launched && stopped.Load() }
			},
			stage: func(t *testing.T, a *controller, cancel func(), stopped *atomic.Bool) {
				t.Helper()
				waitFor(t, func() bool { return a.sent(launched) >= 2 })
				cancel()
				stopped.Store(true)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newController(t)

			var stopped atomic.Bool

			a.mu.Lock()
			tc.before(a, &stopped)
			a.mu.Unlock()

			c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			compute := &pausedFollower{
				followingCompute: newFollowingCompute(c),
				entered:          make(chan struct{}),
				gate:             make(chan struct{}),
			}

			var release sync.Once

			t.Cleanup(func() { release.Do(func() { close(compute.gate) }) })

			cancel, done, _ := runDraining(t, c, compute)

			tc.stage(t, a, cancel, &stopped)

			select {
			case <-compute.entered:
			case <-time.After(15 * time.Second):
				t.Fatal("the process never asked what it holds")
			}

			compute.setHolding(false)

			// THE WAIT ENDS WITHIN ITS SWEEP, 10 ms here, and only the join can hold Run
			// past it.
			select {
			case err := <-done:
				t.Fatalf("Run returned with %v while the following was still running", err)
			case <-time.After(500 * time.Millisecond):
			}

			release.Do(func() { close(compute.gate) })

			select {
			case <-done:
			case <-time.After(15 * time.Second):
				t.Fatal("Run did not return once the following could end")
			}
		})
	}
}

// countingFollower holds nothing it can name.
type countingFollower struct {
	*followingCompute

	asked atomic.Int32
}

func (f *countingFollower) CustodyLeases() []string {
	f.asked.Add(1)

	return nil
}

// A PROCESS NAMING NOTHING SENDS NOTHING: its claim would be a ledger's reads of nothing,
// and an answer that could move it off the controller its lease calls are on.
func TestAProcessNamingNothingClaimsNothing(t *testing.T) {
	a := newController(t)

	a.mu.Lock()
	a.supersede = func(path string, _ int) bool { return path == pollRoute }
	a.mu.Unlock()

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	compute := &countingFollower{followingCompute: newFollowingCompute(c)}

	_, done, _ := runDraining(t, c, compute)

	waitFor(t, func() bool { return compute.asked.Load() >= 3 })

	if n := a.sent(custodyRoute); n != 0 {
		t.Fatalf("a process naming nothing claimed %d times", n)
	}

	compute.setHolding(false)

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the process did not stop once it held nothing")
	}
}

// A PROVED CLAIM KEEPS ITS PROCESS'S SECRET BEFORE IT IS SENT, AND A PLAIN CLAIM NEVER DOES (#2391): the
// claim may make the process a lease's proved holder, so its secret is durable before any fence can move,
// whatever the claim then holds; a keep that fails sends nothing, as could-not-tell; and what the claim held
// is handed on, so earlier processes' kept secrets it made moot are let go.
func TestAProvedClaimKeepsItsSecretBeforeItIsSent(t *testing.T) {
	t.Parallel()

	_, predecessor := custodySecrets(t)

	for _, tc := range []struct {
		name      string
		holds     bool
		proved    bool
		keepErr   error
		kept      int
		sent      int
		afterHeld []string
	}{
		{name: "a proved claim that holds a lease", holds: true, proved: true, kept: 1, sent: 1,
			afterHeld: []string{"l1"}},
		{name: "a proved claim that holds nothing", proved: true, kept: 1, sent: 1},
		{name: "a proved claim whose keep failed", holds: true, proved: true, keepErr: errors.New("the lock was held"),
			kept: 1},
		{name: "a plain claim that holds a lease", holds: true, sent: 1},
	} {
		var (
			kept, sent atomic.Int32
			keptFirst  atomic.Bool
			named      []string
			afterHeld  []string
		)

		keptFirst.Store(true)

		a := newController(t)

		a.mu.Lock()
		a.respond = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != custodyRoute {
				return false
			}

			sent.Add(1)

			if kept.Load() != int32(tc.kept) {
				keptFirst.Store(false)
			}

			var req nodeapi.ClaimCustodyRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)

				return true
			}

			res := nodeapi.ClaimCustodyResponse{Version: nodeapi.Version}
			if tc.holds {
				res.Held = req.LeaseIDs
			}

			w.Header().Set("Content-Type", "application/json")

			if err := json.NewEncoder(w).Encode(res); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}

			return true
		}
		a.mu.Unlock()

		c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL,
			Predecessors: []nodeending.CustodySecret{predecessor},
			BeforeProvedClaim: func(ids []string) error {
				kept.Add(1)
				named = ids

				return tc.keepErr
			},
			AfterProvedClaim: func(held []string) { afterHeld = held },
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		if tc.proved {
			_, err = c.ClaimPredecessors(t.Context(), []string{"l1"})
		} else {
			_, err = c.ClaimCustody(t.Context(), []string{"l1"})
		}

		switch {
		case tc.keepErr != nil && !errors.Is(err, tc.keepErr):
			t.Errorf("%s answered %v, want the keep's failure", tc.name, err)
		case tc.keepErr == nil && err != nil:
			t.Fatalf("%s: %v", tc.name, err)
		}

		if int(kept.Load()) != tc.kept || int(sent.Load()) != tc.sent || !keptFirst.Load() {
			t.Errorf("%s kept its secret %d times and sent %d claims (kept first: %t), want %d and %d, kept first",
				tc.name, kept.Load(), sent.Load(), keptFirst.Load(), tc.kept, tc.sent)
		}

		if tc.kept > 0 && !slices.Equal(named, []string{"l1"}) {
			t.Errorf("%s kept its secret naming %v, want the claim's leases", tc.name, named)
		}

		if !slices.Equal(afterHeld, tc.afterHeld) {
			t.Errorf("%s handed on %v as held, want %v", tc.name, afterHeld, tc.afterHeld)
		}
	}
}

// A CLAIM PRESENTS EVERY SECRET IT HAS, 32 AT A TIME, FOR WHAT THE ONES BEFORE DID NOT MOVE (#2391): a lease
// fenced to a process whose secret is the 36th is moved by a second claim of the other 8; one fenced to the
// 3rd is moved by the first, and no second is sent; and a first claim refused ends it, as an older plane's
// refusal does, never sent again.
func TestAClaimPresentsEverySecretItHas(t *testing.T) {
	t.Parallel()

	predecessors := make([]nodeending.CustodySecret, 40)
	for i := range predecessors {
		s, err := nodeending.NewCustodySecret()
		if err != nil {
			t.Fatalf("NewCustodySecret: %v", err)
		}

		predecessors[i] = s
	}

	for _, tc := range []struct {
		name   string
		holder int
		refuse bool
		sets   []int
	}{
		{name: "fenced to the 36th", holder: 35, sets: []int{32, 8}},
		{name: "fenced to the 3rd", holder: 2, sets: []int{32}},
		{name: "refused", holder: 35, refuse: true, sets: []int{32}},
	} {
		var (
			mu   sync.Mutex
			sets []int
		)

		a := newController(t)

		a.mu.Lock()
		a.respond = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != custodyRoute {
				return false
			}

			var req nodeapi.ClaimCustodyRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)

				return true
			}

			mu.Lock()
			sets = append(sets, len(req.Predecessors))
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")

			if tc.refuse {
				w.WriteHeader(http.StatusBadRequest)
				if err := json.NewEncoder(w).Encode(nodeapi.ErrorResponse{Code: nodeapi.CodeRefused}); err != nil {
					t.Errorf("encode the refusal: %v", err)
				}

				return true
			}

			res := nodeapi.ClaimCustodyResponse{Version: nodeapi.Version}
			if slices.Contains(req.Predecessors, predecessors[tc.holder].Reveal()) {
				res.Held = req.LeaseIDs
			}

			if err := json.NewEncoder(w).Encode(res); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}

			return true
		}
		a.mu.Unlock()

		c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL, Predecessors: predecessors})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		held, err := c.ClaimPredecessors(t.Context(), []string{"l1"})

		mu.Lock()
		got := slices.Clone(sets)
		mu.Unlock()

		if !slices.Equal(got, tc.sets) {
			t.Errorf("%s: the claims presented %v secrets, want %v", tc.name, got, tc.sets)
		}

		switch {
		case tc.refuse && err == nil:
			t.Errorf("%s: answered %v, want its refusal", tc.name, held)
		case !tc.refuse && (err != nil || !slices.Equal(held, []string{"l1"})):
			t.Errorf("%s: held %v (%v), want the lease", tc.name, held, err)
		}
	}
}

// A SUPERSEDED PROCESS CLAIMS ON ITS HOST'S PROOF WHAT THE PLAIN CLAIM DOES NOT MOVE: the job a crashed
// process of this host was given is recorded as that process's, so the plain claim leaves it, and nobody
// else renews a lease this process took over. What the plain claim held is not claimed again. A process
// that may not claim it, and one whose plane is too old to read the proof, send the plain claim alone.
func TestASupersededProcessClaimsWhatItsCrashedPredecessorWasGiven(t *testing.T) {
	for _, tc := range []struct {
		name    string
		proves  bool
		version int
		want    bool
	}{
		{"its host's", true, nodeapi.VersionPredecessorCustody, true},
		{"not its to claim", false, nodeapi.Version, false},
		{"a plane too old", true, nodeapi.VersionPredecessorCustody - 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) { claimsPredecessors(t, tc.proves, tc.version, tc.want) })
	}
}

func claimsPredecessors(t *testing.T, proves bool, version int, want bool) {
	t.Helper()

	_, predecessor := custodySecrets(t)
	a := newController(t)

	var (
		mu     sync.Mutex
		plain  [][]string
		proved []nodeapi.ClaimCustodyRequest
	)

	a.mu.Lock()
	a.supersede = func(path string, _ int) bool { return path == pollRoute }
	a.respond = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != custodyRoute {
			return false
		}

		var req nodeapi.ClaimCustodyRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)

			return true
		}

		res := nodeapi.ClaimCustodyResponse{Version: version, Held: []string{"own"}}

		mu.Lock()
		if req.ProvedOnly {
			proved = append(proved, req)
			res.Held = req.LeaseIDs
		} else {
			plain = append(plain, req.LeaseIDs)
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")

		if err := json.NewEncoder(w).Encode(res); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}

		return true
	}
	a.mu.Unlock()

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL,
		Predecessors: []nodeending.CustodySecret{predecessor}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	compute := newFollowingCompute(c)
	compute.leases = []string{"crashed", "own"}
	compute.proves = proves

	_, done, _ := runDraining(t, c, compute)

	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()

		return len(proved) >= 2 || (!want && len(plain) >= 4)
	})
	compute.setHolding(false)

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the process did not stop once it held nothing")
	}

	mu.Lock()
	defer mu.Unlock()

	if !slices.Equal(plain[0], []string{"crashed", "own"}) {
		t.Errorf("the plain claim named %v, want everything held", plain[0])
	}

	if !want && len(proved) != 0 {
		t.Errorf("made %d proved claims, want none", len(proved))
	}

	for _, req := range proved {
		if !slices.Equal(req.LeaseIDs, []string{"crashed"}) || !slices.Equal(req.Predecessors, []string{predecessor.Reveal()}) {
			t.Errorf("the proved claim named %v with %d secrets, want only the lease the plain one left, on its proof",
				req.LeaseIDs, len(req.Predecessors))
		}
	}
}
