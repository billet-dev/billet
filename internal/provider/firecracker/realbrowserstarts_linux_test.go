//go:build linux

package firecracker

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
// host's load; and it asserts every session started, each released and proved unique, no two
// of a batch given the same tap or veth, and, for a batch at once, its restores taking clearly
// less time from the first's beginning to the last's end than the same number took one after
// another, so the provider did not run them in turn inside. Every session of a batch is
// destroyed and found gone, and the host left with none of their links or rules, before the
// next batch.
//
// Then, unless BILLET_TEST_BROWSER_VIEW is 0, it measures a live view beside the starts (#1332):
// one more session's page changes without end, its live view is read from the guest's view port
// as the node's relay reads it, and its frames a second and the longest wait between two are
// logged idle for ten seconds and then while the largest batch starts at once beside it.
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

	defer func() {
		if os.Getenv("BILLET_TEST_BROWSER_VIEW") == "0" || t.Failed() {
			return
		}

		t.Run("at once beside a streaming view", func(t *testing.T) {
			measureStartsBesideAView(t, p, env, snapshot, evidence, slices.Max(counts))
		})
	}()

	for _, n := range counts {
		var inTurn time.Duration

		for _, together := range []bool{false, true} {
			way := "in turn"
			if together {
				way = "at once"
			}

			if !t.Run(fmt.Sprintf("%d %s", n, way), func(t *testing.T) {
				restores := measureRealStarts(t, p, env, snapshot, evidence, n, together, inTurn, "")
				if !together {
					inTurn = restores
				}
			}) {
				return
			}
		}
	}
}

// realStart is what one session's start took, or why it did not start.
type realStart struct {
	name, session   string
	restore, engine time.Duration
	// began and restored are when its restore began and ended.
	began, restored time.Time
	tap, veth       string
	err             error
}

// measureRealStarts starts n sessions from the golden, at once or one after another, logs what
// each took and what the batch made of the host, asserts each started apart from the others, and
// settles every one. It answers the sum of the batch's restores; inTurn is that of the same
// number started one after another, which a batch at once must clearly beat from its first
// restore's beginning to its last's end. running is the link of a session meant to run on past
// the batch, which its settle leaves alone.
func measureRealStarts(t *testing.T, p *Provider, env realHost, snapshot string, evidence provider.SnapshotEvidence,
	n int, together bool, inTurn time.Duration, running string,
) time.Duration {
	t.Helper()

	starts := make([]realStart, n)

	for i := range starts {
		starts[i] = realStart{name: provider.InstanceName(freshLease(t)), session: freshLease(t)}
	}

	// EVERY SESSION OF THE BATCH SETTLED before the next, those that failed to start included.
	t.Cleanup(func() {
		names := make([]string, 0, len(starts))
		for i := range starts {
			names = append(names, starts[i].name)
		}

		ctx, cancel := teardownContext(t)
		defer cancel()

		var keep []string
		if running != "" {
			keep = append(keep, running)
		}

		if err := settleRealSessions(ctx, p, names, keep...); err != nil {
			t.Errorf("settle the batch: %v", err)
		}
	})

	load := func() string {
		raw, err := os.ReadFile("/proc/loadavg")
		if err != nil {
			return "unread"
		}

		fields := strings.Fields(string(raw))
		if len(fields) < 3 {
			return "unread"
		}

		return strings.Join(fields[:3], " ")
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

	taps, veths := map[string]bool{}, map[string]bool{}

	for i := range starts {
		s := &starts[i]
		if s.err != nil {
			t.Errorf("start %d of %d: %v", i+1, n, s.err)

			continue
		}

		t.Logf("start %d of %d: restored and released in %s, its engine ready %s later (%s to a usable engine)",
			i+1, n, s.restore.Round(time.Millisecond), s.engine.Round(time.Millisecond),
			(s.restore + s.engine).Round(time.Millisecond))

		for _, given := range []struct {
			kind, name string
			seen       map[string]bool
		}{{"tap", s.tap, taps}, {"veth", s.veth, veths}} {
			switch {
			case given.name == "":
				t.Errorf("start %d of %d records no %s", i+1, n, given.kind)
			case given.seen[given.name]:
				t.Errorf("start %d of %d was given %s %q, another of its batch's", i+1, n, given.kind, given.name)
			}

			given.seen[given.name] = true
		}
	}

	// THE RESTORES' SPAN, from the first's beginning to the last's end: AT ONCE MEANS CLEARLY LESS
	// than the same number's restores took in turn, which a provider running them in turn inside
	// would not be.
	var (
		first, last time.Time
		restores    time.Duration
		failed      int
	)

	for i := range starts {
		s := &starts[i]
		if s.err != nil {
			failed++

			continue
		}

		restores += s.restore

		if first.IsZero() || s.began.Before(first) {
			first = s.began
		}

		if s.restored.After(last) {
			last = s.restored
		}
	}

	span := last.Sub(first)

	// JUDGED ONLY OF A WHOLE BATCH: a span of the starts that did not fail is no measure of n
	// at once, and each failure is already an error above.
	if together && n > 1 && inTurn > 0 && failed == 0 {
		t.Logf("%d restores at once spanned %s, %.2f of the %s they took in turn", n, span.Round(time.Millisecond),
			span.Seconds()/inTurn.Seconds(), inTurn.Round(time.Millisecond))

		if span >= inTurn*9/10 {
			t.Errorf("%d restores at once spanned %s against %s in turn: the provider ran them one after another", n,
				span.Round(time.Millisecond), inTurn.Round(time.Millisecond))
		}
	}

	t.Logf("%d sessions started %s in %s, %.1f starts a minute; load %s before, %s after", n,
		map[bool]string{false: "one after another", true: "at once"}[together], wall.Round(time.Millisecond),
		float64(n)/wall.Minutes(), before, after)

	return restores
}

// startRealSession restores s from the golden as a session whose egress is a full workspace's,
// and starts its engine learning the guest's fields, answering what each took and what it was
// given: every failure in s.err, never stopping the test, so it may run beside others.
func startRealSession(ctx context.Context, p *Provider, env realHost, snapshot string,
	evidence provider.SnapshotEvidence, s realStart,
) realStart {
	s.began = time.Now()

	if _, err := p.LaunchBrowser(ctx, provider.Spec{
		Name: s.name, Image: env.image, VCPU: 2, Memory: 4 * config.GiB, Trust: provider.TrustTrusted,
		Egress: egress.Public(), Workload: provider.WorkloadBrowser,
		Workspace: &provider.WorkspaceSpec{WorkspaceID: s.session},
		Browser:   &provider.BrowserSpec{SessionID: s.session},
	}, snapshot, evidence); err != nil {
		s.err = fmt.Errorf("LaunchBrowser: %w", err)

		return s
	}

	s.restored = time.Now()
	s.restore = s.restored.Sub(s.began)

	res, err := resourcesOf(p.jailFor(s.name))
	if err != nil || !res.Released || !res.Unique.proved() || res.Workspace == nil {
		s.err = fmt.Errorf("the session's record says released %t, proved %t, namespace %t (%w)", res.Released,
			res.Unique.proved(), res.Workspace != nil, err)

		return s
	}

	s.tap, s.veth = res.Tap, res.Workspace.Link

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

// measureStartsBesideAView streams one session's live view, its page changing without end, and
// logs what the view was given idle and while n sessions start at once beside it.
func measureStartsBesideAView(t *testing.T, p *Provider, env realHost, snapshot string,
	evidence provider.SnapshotEvidence, n int,
) {
	t.Helper()

	viewer := realStart{name: provider.InstanceName(freshLease(t)), session: freshLease(t)}

	t.Cleanup(func() {
		ctx, cancel := teardownContext(t)
		defer cancel()

		if err := settleRealSession(ctx, p, viewer.name); err != nil {
			t.Errorf("settle the viewed session: %v", err)
		}
	})

	if viewer = startRealSession(t.Context(), p, env, snapshot, evidence, viewer); viewer.err != nil {
		t.Fatalf("start the viewed session: %v", viewer.err)
	}

	// A PAGE THAT NEVER STOPS CHANGING, the newest, which the engine casts; its colour by hue,
	// never written with a # in a data: URL, which would end the page there.
	stream, err := p.DialBrowser(t.Context(), viewer.name, viewer.session, guestbrowser.CDPPort)
	if err != nil {
		t.Fatalf("DialBrowser CDP: %v", err)
	}
	defer stream.Close()

	cdpConn, ok := stream.(net.Conn)
	if !ok {
		t.Fatal("the guest's stream is no net.Conn")
	}

	cdp := dialCDP(t, cdpConn)
	cdp.call(t, "", "Target.createTarget", map[string]any{"url": "data:text/html,<body style=margin:0><canvas id=c " +
		"width=1280 height=800></canvas><script>const x=document.getElementById('c').getContext('2d');" +
		"(function f(){x.fillStyle='hsl('+((Math.random()*360)|0)+',80%,50%)';" +
		"x.fillRect(0,0,1280,800);requestAnimationFrame(f)})()</script>"}, nil)

	view, err := p.DialBrowser(t.Context(), viewer.name, viewer.session, guestbrowser.ViewPort)
	if err != nil {
		t.Fatalf("DialBrowser view: %v", err)
	}

	frames := &viewFrames{}

	var (
		reading sync.WaitGroup
		closing atomic.Bool
	)

	reading.Go(func() { frames.read(view) })
	t.Cleanup(func() {
		closing.Store(true)
		_ = view.Close()
		reading.Wait()
	})

	window := func(what string, least float64, during func()) {
		frames.reset()
		began := time.Now()
		during()
		count, bytes, longest := frames.since()
		elapsed := time.Since(began)
		t.Logf("the view %s: %d frames in %s (%.1f a second, %.1f MiB a second), the longest wait between two %s",
			what, count, elapsed.Round(time.Millisecond), float64(count)/elapsed.Seconds(),
			float64(bytes)/elapsed.Seconds()/(1<<20), longest.Round(time.Millisecond))

		if rate := float64(count) / elapsed.Seconds(); rate < least {
			t.Errorf("the view %s was sent %.1f frames a second, want at least %.0f: its page did not change", what,
				rate, least)
		}

		// THE VIEW STILL STANDS: a stream the starts broke would count no frames and say nothing.
		if err := frames.ended(); err != nil && !closing.Load() {
			t.Errorf("the view ended %s: %v", what, err)
		}
	}

	// AT LEAST THREE FRAMES A SECOND IDLE: a page that changes every frame is sent many more, and
	// one that did not change would be sent none (no measured rate is held here before the run).
	window("idle", 3, func() { time.Sleep(10 * time.Second) })
	// AT LEAST ONE FRAME A SECOND WHILE THE BATCH STARTS: what it costs the view is what is
	// measured (its rate and its longest wait between two), and a view sent nothing failed.
	window(fmt.Sprintf("while %d sessions started at once beside it", n), 1, func() {
		measureRealStarts(t, p, env, snapshot, evidence, n, true, 0, viewer.veth)
	})
}

// viewFrames counts the screencast frames a view port sends, their bytes and the longest wait
// between two, since the last reset.
type viewFrames struct {
	mu      sync.Mutex
	count   int
	bytes   int64
	last    time.Time
	longest time.Duration
	err     error
}

// ended is why the view's read ended, nil while it reads.
func (v *viewFrames) ended() error {
	v.mu.Lock()
	defer v.mu.Unlock()

	return v.err
}

func (v *viewFrames) reset() {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.count, v.bytes, v.last, v.longest = 0, 0, time.Now(), 0
}

func (v *viewFrames) since() (int, int64, time.Duration) {
	v.mu.Lock()
	defer v.mu.Unlock()

	return v.count, v.bytes, max(v.longest, time.Since(v.last))
}

// read reads frames, each a kind byte, a big-endian length and its payload, until r ends,
// keeping why (io.EOF for a clean end).
func (v *viewFrames) read(r io.Reader) {
	var head [5]byte

	end := func(err error) {
		v.mu.Lock()
		defer v.mu.Unlock()

		v.err = err
	}

	for {
		if _, err := io.ReadFull(r, head[:]); err != nil {
			end(err)

			return
		}

		n := binary.BigEndian.Uint32(head[1:])
		if _, err := io.CopyN(io.Discard, r, int64(n)); err != nil {
			end(err)

			return
		}

		if head[0] != 'f' {
			continue
		}

		now := time.Now()

		v.mu.Lock()
		v.count++
		v.bytes += int64(n)
		v.longest = max(v.longest, now.Sub(v.last))
		v.last = now
		v.mu.Unlock()
	}
}
