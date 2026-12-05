//go:build linux

package firecracker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/provider"
)

// BROWSER SESSIONS' STARTS, ONE AFTER ANOTHER AND AT ONCE, ON A REAL HOST (#1132).
//
// A node ran a session's start on its command loop, so it started one at a time whatever its
// room; it now starts as many at once as it runs launches. This measures what that buys on a
// real Firecracker host and proves the provider's start is safe beside itself: from one browser
// golden it starts N sessions (BILLET_TEST_BROWSER_STARTS, default 1,2,4), first one after
// another, as the loop ran them, then all at once, as the node now does. Each start is the
// restore, the uniqueness barrier and the engine's start learning the guest's fields, timed to a
// usable engine. It logs, for each N and each way, every start's restore and engine times, the
// wall time from the first start to the last ready, the starts a minute that makes, and the
// host's load; and it asserts every session started, each released and proved unique, and no
// two of a batch sharing a jail, a tap or a veth. Every session is destroyed and found gone
// before the next batch.
//
// It skips as TestRealFirecrackerRunsABrowserSession does, and runs in the sandbox
// requireRealHost gives it.
func TestRealFirecrackerStartsBrowserSessionsBesideEachOther(t *testing.T) {
	env, pool, ok := requireRealBrowserHost(t)
	if !ok {
		return
	}

	counts := []int{1, 2, 4}

	if raw := os.Getenv("BILLET_TEST_BROWSER_STARTS"); raw != "" {
		counts = nil

		for _, field := range strings.Split(raw, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(field))
			if err != nil || n < 1 || n > 8 {
				t.Fatalf("BILLET_TEST_BROWSER_STARTS=%q is not a list of 1 to 8", raw)
			}

			counts = append(counts, n)
		}
	}

	p, snapshot, evidence := newRealBrowserGolden(t.Context(), t, env, pool, "selftest-starts-")

	for _, n := range counts {
		for _, together := range []bool{false, true} {
			way := "in turn"
			if together {
				way = "at once"
			}

			if !t.Run(fmt.Sprintf("%d %s", n, way), func(t *testing.T) {
				measureRealStarts(t, p, env, snapshot, evidence, n, together)
			}) {
				return
			}
		}
	}
}

// realStart is what one session's start took, or why it did not start.
type realStart struct {
	name, session    string
	restore, engine  time.Duration
	jail, tap, vethH string
	err              error
}

// measureRealStarts starts n sessions from the golden, at once or one after another, logs what
// each took and what the batch made of the host, asserts each started apart from the others, and
// settles every one.
func measureRealStarts(t *testing.T, p *Provider, env realHost, snapshot string, evidence provider.SnapshotEvidence,
	n int, together bool,
) {
	starts := make([]realStart, n)

	for i := range starts {
		starts[i] = realStart{name: provider.InstanceName(freshLease(t)), session: freshLease(t)}
	}

	// EVERY SESSION SETTLED before the next batch, those that failed to start included.
	t.Cleanup(func() {
		for _, s := range starts {
			ctx, cancel := teardownContext(t)
			if err := settleRealSession(ctx, p, s.name); err != nil {
				t.Errorf("settle the session %s: %v", s.name, err)
			}
			cancel()
		}
	})

	load := func() string {
		raw, err := os.ReadFile("/proc/loadavg")
		if err != nil {
			return "unread"
		}

		return strings.Join(strings.Fields(string(raw))[:3], " ")
	}

	before := load()
	began := time.Now()

	if together {
		var wg sync.WaitGroup

		for i := range starts {
			wg.Go(func() { starts[i] = startRealSession(t.Context(), p, env, snapshot, evidence, starts[i]) })
		}

		wg.Wait()
	} else {
		for i := range starts {
			starts[i] = startRealSession(t.Context(), p, env, snapshot, evidence, starts[i])
		}
	}

	wall := time.Since(began)
	after := load()

	jails, taps, veths := map[string]bool{}, map[string]bool{}, map[string]bool{}

	for i, s := range starts {
		if s.err != nil {
			t.Errorf("start %d of %d: %v", i+1, n, s.err)

			continue
		}

		t.Logf("start %d of %d: restored and released in %s, its engine ready %s later (%s to a usable engine)",
			i+1, n, s.restore.Round(time.Millisecond), s.engine.Round(time.Millisecond),
			(s.restore + s.engine).Round(time.Millisecond))

		for _, given := range []struct {
			what string
			seen map[string]bool
		}{{s.jail, jails}, {s.tap, taps}, {s.vethH, veths}} {
			if given.what == "" || given.seen[given.what] {
				t.Errorf("start %d of %d shares %q with another of its batch", i+1, n, given.what)
			}

			given.seen[given.what] = true
		}
	}

	t.Logf("%d sessions started %s in %s, %.1f starts a minute; load %s before, %s after", n,
		map[bool]string{false: "one after another", true: "at once"}[together], wall.Round(time.Millisecond),
		float64(n)/wall.Minutes(), before, after)
}

// startRealSession restores s from the golden as a session whose egress is a full workspace's,
// and starts its engine learning the guest's fields, answering what each took and what it was
// given: every failure in s.err, never stopping the test, so it may run beside others.
func startRealSession(ctx context.Context, p *Provider, env realHost, snapshot string,
	evidence provider.SnapshotEvidence, s realStart,
) realStart {
	began := time.Now()

	if _, err := p.LaunchBrowser(ctx, provider.Spec{
		Name: s.name, Image: env.image, VCPU: 2, Memory: 4 * config.GiB, Trust: provider.TrustTrusted,
		Egress: egress.Public(), Workload: provider.WorkloadBrowser,
		Workspace: &provider.WorkspaceSpec{WorkspaceID: s.session},
		Browser:   &provider.BrowserSpec{SessionID: s.session},
	}, snapshot, evidence); err != nil {
		s.err = fmt.Errorf("LaunchBrowser: %w", err)

		return s
	}

	s.restore = time.Since(began)

	res, err := resourcesOf(p.jailFor(s.name))
	if err != nil || !res.Released || !res.Unique.proved() || res.Workspace == nil {
		s.err = fmt.Errorf("the session's record says released %t, proved %t, namespace %t (%v)", res.Released,
			res.Unique.proved(), res.Workspace != nil, err)

		return s
	}

	s.jail, s.tap, s.vethH = p.jailFor(s.name).dir(), res.Tap, res.Workspace.Link

	engineFrom := time.Now()

	if err := engineStart(ctx, p, s.name, s.session); err != nil {
		s.err = err

		return s
	}

	s.engine = time.Since(engineFrom)

	return s
}

// engineStart starts the session's engine learning the guest's fields on its control port,
// asking again while nothing listens there, within two minutes and within ctx.
func engineStart(ctx context.Context, p *Provider, name, session string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	chosen := guestbrowser.Identity{
		Locale: "en-US", Languages: []string{"en-US", "en"}, Timezone: "UTC",
		Screen: guestbrowser.Size{Width: 1920, Height: 1080}, Window: guestbrowser.Size{Width: 1280, Height: 800},
		Scale: 1,
	}

	for {
		stream, err := p.DialBrowser(ctx, name, session, guestbrowser.ControlPort)
		if err == nil {
			conn, ok := stream.(net.Conn)
			if !ok {
				_ = stream.Close()

				return errors.New("the guest's stream is no net.Conn")
			}

			_, err := guestbrowser.StartLearning(ctx, conn, chosen, nil, 0)
			_ = conn.Close()

			if err != nil {
				return fmt.Errorf("the engine's control port: %w", err)
			}

			return nil
		}

		if !errors.Is(err, provider.ErrNoGuestListener) || ctx.Err() != nil {
			return fmt.Errorf("reach the engine on port %d: %w", guestbrowser.ControlPort, err)
		}

		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
}

