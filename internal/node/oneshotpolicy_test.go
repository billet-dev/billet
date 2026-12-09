package node

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
)

// flakyPlane answers its first fails asks as a plane that cannot be reached, and every
// later one allowed, or refused when refuse is set.
type flakyPlane struct {
	fails  int32
	refuse bool
	asked  atomic.Int32
}

func (p *flakyPlane) CacheAllowed(context.Context, config.CacheKind, string, string) (bool, error) {
	if p.asked.Add(1) <= p.fails {
		return false, errPlaneUnreachable
	}

	return !p.refuse, nil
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
	refuse  error
}

func (c *pausedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.at
}

func (c *pausedClock) wait(_ context.Context, d time.Duration) error {
	if c.session != nil {
		if c.session.mu.TryLock() {
			c.session.mu.Unlock()
		} else {
			c.mu.Lock()
			c.locked = true
			c.mu.Unlock()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pauses = append(c.pauses, d)
	if c.refuse != nil {
		return c.refuse
	}
	c.at = c.at.Add(d)

	return nil
}

func (c *pausedClock) waited() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	var total time.Duration
	for _, d := range c.pauses {
		total += d
	}

	return total
}

// oneShotService is a cache service with one trusted-only session naming a repository,
// asking plane, on a clock only its pauses move.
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

// askStickyDisk asks for a sticky disk as the action does.
func askStickyDisk(t *testing.T, service *CacheService, token string) int {
	t.Helper()

	return cacheRequest(t, service, token, "/v1/volumes", map[string]any{
		"key": "acme/api/npm", "size_bytes": int64(1 << 30),
	}).Code
}

// askDockerStore asks for the Docker image store as the guest does.
func askDockerStore(t *testing.T, service *CacheService, token string) int {
	t.Helper()

	return cacheRequest(t, service, token, "/v1/docker-store", map[string]any{"architecture": "amd64"}).Code
}

// A ONE-SHOT ATTACH ASKS A PLANE THAT DID NOT ANSWER AGAIN, AND IS SERVED ONCE IT DOES
// (#1773): a sticky disk's attach and the Docker image store's, with nothing the plane
// allowed remembered, each pausing between asks without holding the session's lock.
func TestAOneShotAttachAsksThePlaneAgainUntilItAnswers(t *testing.T) {
	t.Parallel()

	for name, attach := range map[string]func(*testing.T, *CacheService, string) int{
		"sticky disk": askStickyDisk, "docker store": askDockerStore,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			plane := &flakyPlane{fails: 2}
			service, clock, token := oneShotService(t, plane)

			if code := attach(t, service, token); code != http.StatusCreated {
				t.Fatalf("attach after two asks the plane did not answer = %d, want created", code)
			}
			if got := plane.asked.Load(); got != 3 {
				t.Errorf("the plane was asked %d times, want 3", got)
			}
			if len(clock.pauses) != 2 || clock.pauses[0] != oneShotPolicyPause {
				t.Errorf("paused %v between asks, want two pauses of %v", clock.pauses, oneShotPolicyPause)
			}
			if clock.locked {
				t.Error("the session's lock was held while the attach waited for the plane")
			}
		})
	}
}

// A PLANE THAT NEVER ANSWERS IS ASKED NO LONGER THAN oneShotPolicyWait, AND THE ATTACH IS
// REFUSED AS COULD-NOT-TELL, never served on the retry's own word.
func TestAOneShotAttachGivesUpWithinItsBound(t *testing.T) {
	t.Parallel()

	for name, attach := range map[string]func(*testing.T, *CacheService, string) int{
		"sticky disk": askStickyDisk, "docker store": askDockerStore,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			plane := &flakyPlane{fails: 1 << 30}
			service, clock, token := oneShotService(t, plane)
			session := service.byToken[token]

			if code := attach(t, service, token); code != http.StatusForbidden {
				t.Fatalf("attach with the plane never answering = %d, want refused", code)
			}
			if asked := plane.asked.Load(); asked < 2 {
				t.Errorf("the plane was asked %d time(s), want it asked again", asked)
			}
			// EVERY ASK ENDS BY THE BOUND, the last one's own actionsPolicyLimit included.
			if waited := clock.waited(); waited+actionsPolicyLimit > oneShotPolicyWait || waited == 0 {
				t.Errorf("paused %v in all, want some, and room for the last ask's %v within %v", waited,
					actionsPolicyLimit, oneShotPolicyWait)
			}
			if name == "sticky disk" && session.building[config.CacheSticky] != alloc.BuildCacheUnavailable {
				t.Errorf("the refusal is recorded as %q, want unavailable", session.building[config.CacheSticky])
			}
		})
	}
}

// A DEFINITE ANSWER IS NEVER ASKED AGAIN: a refusal ends the attach at its first ask, and
// a remembered "allowed" serves it without a pause.
func TestAOneShotAttachTakesADefiniteAnswerAtOnce(t *testing.T) {
	t.Parallel()

	t.Run("refused", func(t *testing.T) {
		t.Parallel()

		plane := &flakyPlane{refuse: true}
		service, clock, token := oneShotService(t, plane)
		if code := askStickyDisk(t, service, token); code != http.StatusForbidden {
			t.Fatalf("attach the plane refused = %d, want refused", code)
		}
		if asked := plane.asked.Load(); asked != 1 || len(clock.pauses) != 0 {
			t.Errorf("a refusal was asked %d time(s) with pauses %v, want once and none", asked, clock.pauses)
		}
	})

	t.Run("remembered", func(t *testing.T) {
		t.Parallel()

		plane := &flakyPlane{}
		service, clock, token := oneShotService(t, plane)
		service.servingPolicy(t.Context(), config.CacheSticky, "acme", "api")
		plane.fails = 1 << 30
		if code := askStickyDisk(t, service, token); code != http.StatusCreated {
			t.Fatalf("attach by a remembered answer = %d, want created", code)
		}
		if asked := plane.asked.Load(); asked != 2 || len(clock.pauses) != 0 {
			t.Errorf("the plane was asked %d times with pauses %v, want once more and none", asked,
				clock.pauses)
		}
	})
}

// A GUEST THAT STOPS WAITING ENDS THE RETRY: a pause its request's end cuts short is the
// last, and the attach answers could-not-tell.
func TestAOneShotAttachEndsWithItsRequest(t *testing.T) {
	t.Parallel()

	plane := &flakyPlane{fails: 1 << 30}
	service, clock, token := oneShotService(t, plane)
	clock.refuse = context.Canceled

	if code := askStickyDisk(t, service, token); code != http.StatusForbidden {
		t.Fatalf("attach whose request ended = %d, want refused", code)
	}
	if asked := plane.asked.Load(); asked != 1 || len(clock.pauses) != 1 {
		t.Errorf("the plane was asked %d time(s) over pauses %v, want once and one", asked, clock.pauses)
	}
}

// A CACHE ITS TIER TURNS OFF IS REFUSED WITHOUT ASKING THE KILL SWITCH: neither attach
// asks a plane, or waits on one, for a cache the job may not have whatever it answers.
func TestAOneShotAttachOfACacheTurnedOffAsksNothing(t *testing.T) {
	t.Parallel()

	for name, attach := range map[string]func(*testing.T, *CacheService, string) int{
		"sticky disk": askStickyDisk, "docker store": askDockerStore,
	} {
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

			if code := attach(t, service, off.Token); code != http.StatusForbidden {
				t.Fatalf("attach of a cache its tier turns off = %d, want refused", code)
			}
			if asked := plane.asked.Load(); asked != 0 {
				t.Errorf("the plane was asked %d time(s) about a cache the tier turns off", asked)
			}
		})
	}
}
