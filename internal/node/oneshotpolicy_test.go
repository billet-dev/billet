package node

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
)

// errSilentPlane is an ask the plane gave no answer to, said as nodeclient says it.
var errSilentPlane = silentPlane{}

type silentPlane struct{}

func (silentPlane) Error() string { return "dial tcp 10.3.1.117:7717: i/o timeout" }
func (silentPlane) NoAnswer()     {}

// errPlaneAnswered is an error the plane answered with: it refused this node.
var errPlaneAnswered = errors.New("nodeclient: the control plane refused this node")

// flakyPlane gives no answer to its first fails asks, each taking actionsPolicyLimit on
// clock when one is set, then allows every later one, or refuses it when refuse is set.
// answered makes every ask an error the plane answered with, and cancel is called at the
// first ask.
type flakyPlane struct {
	fails    int32
	refuse   bool
	answered bool
	clock    *pausedClock
	cancel   context.CancelFunc
	asked    atomic.Int32
}

func (p *flakyPlane) CacheAllowed(context.Context, config.CacheKind, string, string) (bool, error) {
	asked := p.asked.Add(1)
	if p.cancel != nil {
		p.cancel()
	}
	switch {
	case p.answered:
		return false, errPlaneAnswered
	case asked <= p.fails:
		if p.clock != nil {
			p.clock.advance(actionsPolicyLimit)
		}

		return false, errSilentPlane
	default:
		return !p.refuse, nil
	}
}

func (p *flakyPlane) ActionsCacheAllowed(ctx context.Context, owner, repository string) (bool, error) {
	return p.CacheAllowed(ctx, config.CacheActions, owner, repository)
}

// pausedClock is a CacheService's clock and wait together: a pause moves the clock on
// by its length at once, and each records whether the session's lock was free then.
type pausedClock struct {
	mu      sync.Mutex
	at      time.Time
	pauses  []time.Duration
	locked  bool
	session *cacheSession
}

func (c *pausedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.at
}

func (c *pausedClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func (c *pausedClock) wait(_ context.Context, d time.Duration) error {
	if c.session.mu.TryLock() {
		c.session.mu.Unlock()
	} else {
		c.mu.Lock()
		c.locked = true
		c.mu.Unlock()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pauses = append(c.pauses, d)
	c.at = c.at.Add(d)

	return nil
}

func (c *pausedClock) paused() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]time.Duration(nil), c.pauses...)
}

// oneShotService is a cache service with one trusted-only session naming a repository,
// asking plane, on a clock only its pauses and the plane's silences move.
func oneShotService(t *testing.T, plane CachePolicy) (*CacheService, *pausedClock, string) {
	t.Helper()

	service, err := NewCacheService("http://172.20.0.1:7718", "test-deployment", t.TempDir(),
		&fakeCacheStore{}, &fakeVolumeAttacher{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewCacheService: %v", err)
	}
	service.SetCachePolicy(plane)
	credentials, err := service.PrepareScoped("billet-one", CacheSessionScope{
		Trust: provider.TrustTrusted, Owner: "acme", Repository: "api",
	})
	if err != nil {
		t.Fatalf("PrepareScoped: %v", err)
	}
	clock := &pausedClock{at: time.Date(2026, 12, 8, 20, 34, 58, 0, time.UTC),
		session: service.byToken[credentials.Token]}
	service.now, service.wait = clock.now, clock.wait

	return service, clock, credentials.Token
}

// oneShotAttach is one of the two attaches decided once for a job, asked on ctx.
type oneShotAttach func(t *testing.T, ctx context.Context, service *CacheService, token string) int

// askStickyDisk asks for a sticky disk as the action does.
func askStickyDisk(t *testing.T, ctx context.Context, service *CacheService, token string) int {
	t.Helper()

	return cacheRequestWithin(t, ctx, service, token, "/v1/volumes", map[string]any{
		"key": "acme/api/npm", "size_bytes": int64(1 << 30),
	}).Code
}

// askDockerStore asks for the Docker image store as the guest does.
func askDockerStore(t *testing.T, ctx context.Context, service *CacheService, token string) int {
	t.Helper()

	return cacheRequestWithin(t, ctx, service, token, "/v1/docker-store", map[string]any{"architecture": "amd64"}).Code
}

var oneShotAttaches = map[string]oneShotAttach{"sticky disk": askStickyDisk, "docker store": askDockerStore}

// refusedAs is what the session recorded of an attach the kill switch did not allow.
func refusedAs(service *CacheService, token, name string) string {
	session := service.byToken[token]
	if name == "docker store" {
		return session.observed.ImageCache
	}

	return string(session.building[config.CacheSticky])
}

// pausedWithinAQuarter is whether every pause is oneShotPolicyPause give or take a quarter.
func pausedWithinAQuarter(pauses []time.Duration) bool {
	for _, d := range pauses {
		if d < oneShotPolicyPause*3/4 || d > oneShotPolicyPause*5/4 {
			return false
		}
	}

	return true
}

// A ONE-SHOT ATTACH ASKS A PLANE THAT GAVE NO ANSWER AGAIN, AND IS SERVED ONCE IT DOES
// (#1773): a sticky disk's attach and the Docker image store's, with nothing the plane
// allowed remembered, each pausing between asks without holding the session's lock.
func TestAOneShotAttachAsksThePlaneAgainUntilItAnswers(t *testing.T) {
	t.Parallel()

	for name, attach := range oneShotAttaches {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			plane := &flakyPlane{fails: 2}
			service, clock, token := oneShotService(t, plane)

			if code := attach(t, t.Context(), service, token); code != http.StatusCreated {
				t.Fatalf("attach after two asks the plane gave no answer to = %d, want created", code)
			}
			if got := plane.asked.Load(); got != 3 {
				t.Errorf("the plane was asked %d times, want 3", got)
			}
			if pauses := clock.paused(); len(pauses) != 2 || !pausedWithinAQuarter(pauses) {
				t.Errorf("paused %v between asks, want two pauses of %v give or take a quarter", pauses,
					oneShotPolicyPause)
			}
			if clock.locked {
				t.Error("the session's lock was held while the attach waited for the plane")
			}
		})
	}
}

// A PLANE THAT NEVER ANSWERS IS ASKED NO LONGER THAN oneShotPolicyWait, EACH ASK'S OWN
// BOUND INCLUDED, AND THE ATTACH IS REFUSED AS COULD-NOT-TELL, never served on the
// retry's own word.
func TestAOneShotAttachGivesUpWithinItsBound(t *testing.T) {
	t.Parallel()

	for name, attach := range oneShotAttaches {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			plane := &flakyPlane{fails: 1 << 30}
			service, clock, token := oneShotService(t, plane)
			plane.clock = clock
			started := clock.now()

			if code := attach(t, t.Context(), service, token); code != http.StatusForbidden {
				t.Fatalf("attach with the plane never answering = %d, want refused", code)
			}
			if asked := plane.asked.Load(); asked < 3 {
				t.Errorf("the plane was asked %d time(s) within %v, want at least 3", asked, oneShotPolicyWait)
			}
			if took := clock.now().Sub(started); took > oneShotPolicyWait {
				t.Errorf("the attach took %v of the plane's silences and its pauses, past %v", took,
					oneShotPolicyWait)
			}
			if got := refusedAs(service, token, name); got != "unavailable" {
				t.Errorf("the refusal is recorded as %q, want unavailable", got)
			}
		})
	}
}

// A REFUSAL AFTER A SILENCE IS A REFUSAL: the attach is refused as the operator's choice,
// never asked again, and never served.
func TestAOneShotAttachRefusedOnItsSecondAskIsRefused(t *testing.T) {
	t.Parallel()

	for name, attach := range oneShotAttaches {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			plane := &flakyPlane{fails: 1, refuse: true}
			service, _, token := oneShotService(t, plane)

			if code := attach(t, t.Context(), service, token); code != http.StatusForbidden {
				t.Fatalf("attach refused on its second ask = %d, want refused", code)
			}
			if asked := plane.asked.Load(); asked != 2 {
				t.Errorf("the plane was asked %d times, want twice", asked)
			}
			if name == "sticky disk" && refusedAs(service, token, name) != string(alloc.BuildCacheDisabled) {
				t.Errorf("the refusal is recorded as %q, want disabled", refusedAs(service, token, name))
			}
		})
	}
}

// A DEFINITE ANSWER IS NEVER ASKED AGAIN: a refusal ends the attach at its first ask, an
// error the plane answered with is the plane's word, and a remembered "allowed" serves it
// without a pause.
func TestAOneShotAttachTakesADefiniteAnswerAtOnce(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		plane *flakyPlane
		want  int
	}{
		"refused":        {&flakyPlane{refuse: true}, http.StatusForbidden},
		"answered error": {&flakyPlane{answered: true}, http.StatusForbidden},
		"remembered":     {&flakyPlane{}, http.StatusCreated},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			service, clock, token := oneShotService(t, tc.plane)
			wantAsks := int32(1)
			if name == "remembered" {
				service.servingPolicy(t.Context(), config.CacheSticky, "acme", "api")
				tc.plane.fails, wantAsks = 1<<30, 2
			}
			if code := askStickyDisk(t, t.Context(), service, token); code != tc.want {
				t.Fatalf("attach = %d, want %d", code, tc.want)
			}
			if asked, pauses := tc.plane.asked.Load(), clock.paused(); asked != wantAsks || len(pauses) != 0 {
				t.Errorf("the plane was asked %d time(s) with pauses %v, want %d and none", asked, pauses, wantAsks)
			}
		})
	}
}

// A SESSION WHOSE WINDOW ENDED UNANSWERED ASKS ONCE FOR oneShotSpentFor: a job's Docker
// store and its sticky disks do not each wait out a silent plane, and one asked after
// that waits again.
func TestAOneShotAttachAfterAnUnansweredWindowAsksOnce(t *testing.T) {
	t.Parallel()

	plane := &flakyPlane{fails: 1 << 30}
	service, clock, token := oneShotService(t, plane)
	plane.clock = clock

	if code := askDockerStore(t, t.Context(), service, token); code != http.StatusForbidden {
		t.Fatalf("the first attach with the plane silent = %d, want refused", code)
	}
	asked, paused := plane.asked.Load(), len(clock.paused())
	if paused == 0 {
		t.Fatal("the first attach never waited for the plane")
	}

	if code := askStickyDisk(t, t.Context(), service, token); code != http.StatusForbidden {
		t.Fatalf("the next attach = %d, want refused", code)
	}
	if plane.asked.Load() != asked+1 || len(clock.paused()) != paused {
		t.Errorf("the next attach within %v asked %d more time(s) and paused %d more, want once and none",
			oneShotSpentFor, plane.asked.Load()-asked, len(clock.paused())-paused)
	}

	clock.advance(oneShotSpentFor)
	asked, paused = plane.asked.Load(), len(clock.paused())
	if code := askStickyDisk(t, t.Context(), service, token); code != http.StatusForbidden {
		t.Fatalf("an attach after %v = %d, want refused", oneShotSpentFor, code)
	}
	if plane.asked.Load() < asked+2 || len(clock.paused()) == paused {
		t.Errorf("an attach after %v asked %d more time(s), want the plane asked again", oneShotSpentFor,
			plane.asked.Load()-asked)
	}
}

// A GUEST THAT STOPS WAITING ENDS THE RETRY: an ask its request's end cut short is the
// last, nothing is paused, and the attach answers that the cache could not be had.
func TestAOneShotAttachEndsWithItsRequest(t *testing.T) {
	t.Parallel()

	for name, attach := range oneShotAttaches {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			plane := &flakyPlane{fails: 1 << 30, cancel: cancel}
			service, clock, token := oneShotService(t, plane)

			if code := attach(t, ctx, service, token); code != http.StatusServiceUnavailable {
				t.Fatalf("attach whose request ended = %d, want unavailable", code)
			}
			if asked, pauses := plane.asked.Load(), clock.paused(); asked != 1 || len(pauses) != 0 {
				t.Errorf("the plane was asked %d time(s) over pauses %v, want once and none", asked, pauses)
			}
		})
	}
}

// A CACHE ITS TIER TURNS OFF IS REFUSED WITHOUT ASKING THE KILL SWITCH: neither attach
// asks a plane, or waits on one, for a cache the job may not have whatever it answers.
func TestAOneShotAttachOfACacheTurnedOffAsksNothing(t *testing.T) {
	t.Parallel()

	for name, attach := range oneShotAttaches {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			plane := &flakyPlane{}
			service, _, _ := oneShotService(t, plane)
			off, err := service.PrepareScoped("billet-off", CacheSessionScope{
				Trust: provider.TrustTrusted, Owner: "acme", Repository: "api",
				Cache: &config.CacheSpec{Publish: config.CachePublishTrustedOnly, Owner: "acme", Repository: "api"},
			})
			if err != nil {
				t.Fatalf("PrepareScoped: %v", err)
			}

			if code := attach(t, t.Context(), service, off.Token); code != http.StatusForbidden {
				t.Fatalf("attach of a cache its tier turns off = %d, want refused", code)
			}
			if asked := plane.asked.Load(); asked != 0 {
				t.Errorf("the plane was asked %d time(s) about a cache the tier turns off", asked)
			}
		})
	}
}

// A DOCKER STORE THE SESSION CANNOT HAVE IS REFUSED BEFORE THE KILL SWITCH IS ASKED: a
// second request for the store answers at once, whatever the plane is doing.
func TestADockerStoreRequestRefusedAnywayAsksNothing(t *testing.T) {
	t.Parallel()

	plane := &flakyPlane{}
	service, _, token := oneShotService(t, plane)
	if code := askDockerStore(t, t.Context(), service, token); code != http.StatusCreated {
		t.Fatalf("the first request for the store = %d, want created", code)
	}
	plane.fails = 1 << 30
	asked := plane.asked.Load()

	if code := askDockerStore(t, t.Context(), service, token); code != http.StatusConflict {
		t.Fatalf("a second request for the store = %d, want its slot refused", code)
	}
	if plane.asked.Load() != asked {
		t.Errorf("a second request for the store asked the plane %d time(s)", plane.asked.Load()-asked)
	}

	// A SESSION THAT HAS ENDED is refused at once too.
	ended, clock, endedToken := oneShotService(t, plane)
	clock.session.mu.Lock()
	clock.session.closed = true
	clock.session.mu.Unlock()
	asked = plane.asked.Load()
	if code := askDockerStore(t, t.Context(), ended, endedToken); code != http.StatusGone {
		t.Fatalf("a request for the store of a session that has ended = %d, want gone", code)
	}
	if plane.asked.Load() != asked {
		t.Errorf("a request for the store of a session that has ended asked the plane %d time(s)",
			plane.asked.Load()-asked)
	}
}
