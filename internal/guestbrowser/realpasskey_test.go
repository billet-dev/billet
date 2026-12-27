//go:build linux

package guestbrowser

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// EVERY LAUNCH CARRIES THE FILTER ONCE, whatever its mode and whatever its hook adds: Chrome reads
// the last --enable-features alone. What it says is read here as Chrome reads it.
func TestEveryLaunchRefusesPasskeys(t *testing.T) {
	t.Parallel()

	fresh := NewEngine(Config{Proxy: "http://192.0.2.1:3128"})
	fresh.freshBoot = true

	for mode, e := range map[string]*Engine{
		"guest": NewEngine(Config{}), "microvm": NewEngine(Config{MicroVM: true, EgressPort: 9223}), "container": fresh,
	} {
		for _, id := range []Identity{validIdentity(), compactIdentity(), headless(validIdentity())} {
			var features []string

			for _, arg := range e.launchArgs(&browser{id: id, profile: "/p"}, Addition{Args: []string{"--x"}}) {
				// A SWITCH WITH NO VALUE COUNTS: as the last, it is no features at all.
				switch name, v, _ := strings.Cut(arg, "="); name {
				case "--enable-features":
					features = append(features, v)
				case "--disable-features":
					if v != noPaymentApp {
						t.Errorf("%s: the launch carries %s", mode, arg)
					}
				}
			}

			if len(features) != 1 {
				t.Fatalf("%s: the launch names features %d times, want once: %q", mode, len(features), features)
			}

			raw, ok := strings.CutPrefix(features[0], "WebAuthenticationFilter:json/")
			if !ok {
				t.Fatalf("%s: the launch's features are %q", mode, features[0])
			}

			decoded, err := url.PathUnescape(raw)
			if err != nil {
				t.Fatal(err)
			}

			var filter struct {
				Filters []map[string]string `json:"filters"`
			}
			if err := json.Unmarshal([]byte(decoded), &filter); err != nil {
				t.Fatalf("%s: Chrome could not read %s: %v", mode, decoded, err)
			}

			// NO OPERATION NAMED IS BOTH, creating and signing in.
			if len(filter.Filters) != 1 || len(filter.Filters[0]) != 2 || filter.Filters[0]["rp_id"] != "*" ||
				filter.Filters[0]["action"] != "block" {
				t.Errorf("%s: the filter is %s", mode, decoded)
			}
		}
	}
}

// passkeyPage asks for what its hash names when its button is clicked, in a frame of another
// origin for a hash that begins "frame-", and says what became of it and of the input it was sent.
const passkeyPage = `<!doctype html><title>passkey</title><body style="margin:0">
<button id=ask style="position:absolute;left:0;top:0;width:100px;height:40px">ask</button>
<button id=other style="position:absolute;left:0;top:200px;width:100px;height:40px">other</button>
<input id=field style="position:absolute;left:200px;top:200px;width:200px;height:40px">
<script>
const state = {asked: false, clicks: 0, keys: 0, out: "", ms: 0}, what = location.hash.slice(1), rp = location.hostname;
const challenge = new Uint8Array(32), id = new Uint8Array(16);
const asks = {
  get: () => navigator.credentials.get({publicKey: {challenge, rpId: rp}}),
  known: () => navigator.credentials.get({publicKey: {challenge, rpId: rp,
    allowCredentials: [{type: "public-key", id, transports: ["internal", "hybrid"]}]}}),
  conditional: () => navigator.credentials.get({mediation: "conditional", publicKey: {challenge, rpId: rp}}),
  create: () => navigator.credentials.create({publicKey: {challenge, rp: {name: "x", id: rp},
    user: {id, name: "u", displayName: "u"}, pubKeyCredParams: [{type: "public-key", alg: -7}]}}),
};
other.onclick = () => state.clicks++;
field.onkeydown = () => state.keys++;
ask.onclick = () => {
  if (state.asked) return;
  const began = performance.now(), say = (s) => {
    Object.assign(state, s);
    if (parent !== window) parent.postMessage(s, "*");
  };
  say({asked: true});
  asks[what]().then(() => "satisfied", (e) => e.name)
    .then((out) => say({out, ms: performance.now() - began}));
};
if (what.startsWith("frame-")) {
  const f = document.createElement("iframe");
  f.allow = "publickey-credentials-get *; publickey-credentials-create *";
  f.style = "position:absolute;left:0;top:0;width:150px;height:60px;border:0;background:white";
  f.onload = () => state.framed = true;
  f.src = "http://framed.localhost:" + location.port + "/#" + what.slice(6);
  document.body.append(f);
  addEventListener("message", (e) => Object.assign(state, e.data));
}
</script>`

// clickAt clicks the page at x and y, as a viewer's pointer does.
func (r *realEngine) clickAt(t *testing.T, session string, x, y int) {
	t.Helper()

	for _, kind := range []string{"mousePressed", "mouseReleased"} {
		r.call(t, session, "Input.dispatchMouseEvent",
			map[string]any{"type": kind, "x": x, "y": y, "button": "left", "clickCount": 1})
	}
}

// A PASSKEY REQUEST IS REFUSED, NEVER SATISFIED, AND TAKES NO INPUT FROM THE PAGE (#2452): each way
// a page asks for one is told NotAllowedError at once, and the page's clicks and keys still reach
// it. Without the engine's filter Chrome's own dialog takes them, and no request is answered.
func TestRealChromeRefusesPasskeysAndKeepsTheInput(t *testing.T) {
	r := newRealEngine(t)

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeBody(w, passkeyPage)
	}), ReadHeaderTimeout: 10 * time.Second}

	served := make(chan error, 1)

	go func() { served <- srv.Serve(l) }()

	t.Cleanup(func() {
		_ = srv.Close()

		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the passkey site: %v", err)
		}
	})

	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	for mode, base := range map[string]Identity{"headful": desktopIdentity(), "headless": headless(desktopIdentity())} {
		t.Run(mode, func(t *testing.T) {
			started, err := r.Start(t.Context(), r.learned(t, base), false, nil, false, nil)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}

			// THE ENGINE'S OWN CHECK, which an image's validation asks, says what a page finds below.
			if got, err := r.Passkeys(t.Context(), started.Launch); err != nil || got != PasskeysRefused {
				t.Errorf("the engine found passkeys %q, %v; want them refused", got, err)
			}

			// EACH IN A TAB OF ITS OWN, left open behind the next.
			for _, what := range []string{"get", "known", "conditional", "create", "frame-get", "frame-create"} {
				t.Run(what, func(t *testing.T) { r.asksForAPasskey(t, "http://localhost:"+port+"/#"+what) })
			}

			if _, err := r.Stop(t.Context(), started.Launch, false); err != nil {
				t.Fatalf("Stop: %v", err)
			}
		})
	}
}

// A CHROME WITHOUT THE FILTER IS FOUND NOT TO REFUSE, by the engine's own check that an image's
// validation asks: the engine's switch is overridden as a Chrome that no longer knew it would ignore
// it. Each kind of request is left waiting on its own, and one asked behind another tab is unready,
// never refused, in either Chrome.
func TestRealChromeWithoutTheFilterIsFoundNotToRefuse(t *testing.T) {
	r := newRealEngine(t)

	// ROOT'S OWN, as the engine asks of its Chrome's path.
	const dir = "/opt/billet-unfiltered"
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	unfiltered := filepath.Join(dir, "chrome")
	// THE LAST --enable-features IS THE ONE CHROME READS.
	if err := forkSafeWriteFile(unfiltered, []byte("#!/bin/sh\nexec "+r.cfg.Chrome+" \"$@\" --enable-features=\n"),
		0o755); err != nil {
		t.Fatal(err)
	}

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeBody(w, "<!doctype html><title>a page</title><script>let clicks = 0, asks = 0;"+
			"addEventListener('click', () => clicks++);"+
			"for (const kind of ['get', 'create']) { const ask = navigator.credentials[kind].bind(navigator.credentials);"+
			"navigator.credentials[kind] = (o) => (asks++, ask(o)); }</script>")
	}), ReadHeaderTimeout: 10 * time.Second}

	served := make(chan error, 1)

	go func() { served <- srv.Serve(l) }()

	t.Cleanup(func() {
		_ = srv.Close()

		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the page's site: %v", err)
		}
	})

	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	page := "http://localhost:" + port + "/"

	for name, c := range map[string]struct {
		chrome, told string
		// asks is how often each request is made: one left waiting once more.
		asks int
		want PasskeyAnswer
	}{
		"with the filter":    {r.cfg.Chrome, "NotAllowedError", 1, PasskeysRefused},
		"without the filter": {unfiltered, "waiting", 2, PasskeysNotRefused},
	} {
		for mode, base := range map[string]Identity{"headful": desktopIdentity(), "headless": headless(desktopIdentity())} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				r.cfg.Chrome = c.chrome
				if err := os.WriteFile(r.hardened, proofOf(c.chrome), 0o644); err != nil {
					t.Fatal(err)
				}

				started, err := r.Start(t.Context(), r.learned(t, base), false, nil, false, nil)
				if err != nil {
					t.Fatalf("Start: %v", err)
				}

				// ASKED TWICE: the first leaves nothing open that answers for the second.
				for range 2 {
					if got, err := r.Passkeys(t.Context(), started.Launch); err != nil || got != c.want {
						t.Errorf("the engine found passkeys %q, %v; want %s", got, err, c.want)
					}
				}

				behind, front := r.page(t, page), r.page(t, page)
				r.call(t, front, "Page.bringToFront", nil)

				for i, what := range []string{"get", "create"} {
					if said, err := askPasskey(t.Context(), r.cur.cdp, front, what); err != nil || said != c.told {
						t.Errorf("%s was told %q, %v; want %s", what, said, err, c.told)
					}

					var asks int

					r.eval(t, front, "asks", &asks)

					if asks != (i+1)*c.asks {
						t.Errorf("by %s the page had asked %d times, want %d", what, asks, (i+1)*c.asks)
					}

					// THE PAGE HAS ITS INPUT BACK, whatever its request opened, before anything closes it.
					var before, after int

					r.eval(t, front, "clicks", &before)
					r.clickAt(t, front, 200, 200)

					for deadline := time.Now().Add(5 * time.Second); after != before+1 && time.Now().Before(deadline); {
						time.Sleep(20 * time.Millisecond)
						r.eval(t, front, "clicks", &after)
					}

					if after != before+1 {
						t.Errorf("after %s the page was sent %d of 1 clicks", what, after-before)
					}

					if said, err := askPasskey(t.Context(), r.cur.cdp, behind, what); err != nil || said != passkeyUnready {
						t.Errorf("%s behind another tab was told %q, %v; want it unready", what, said, err)
					}
				}

				if _, err := r.Stop(t.Context(), started.Launch, false); err != nil {
					t.Fatalf("Stop: %v", err)
				}
			})
		}
	}
}

// A LAUNCH HELD TO A LIST OF ALLOWED HOSTS IS ASKED TOO (#2452): its policy allows the check's own page,
// and is still in force for any other.
func TestRealChromeSaysOfAListedLaunchsPasskeys(t *testing.T) {
	r := newRealEngine(t)

	started, err := r.Start(t.Context(), r.learned(t, desktopIdentity()), false, []string{"www.example.com"}, false, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	began := time.Now()

	if got, err := r.Passkeys(t.Context(), started.Launch); err != nil || got != PasskeysRefused {
		t.Errorf("the engine found passkeys %q, %v; want them refused", got, err)
	}

	t.Logf("the check took %s", time.Since(began).Round(time.Millisecond))

	var went struct {
		ErrorText string `json:"errorText"`
	}

	if err := r.running(t).cdp.Call(t.Context(), r.page(t, "about:blank"), "Page.navigate",
		map[string]any{"url": "http://unlisted.example/"}, &went); err != nil {
		t.Fatalf("Page.navigate: %v", err)
	}

	if went.ErrorText != "net::ERR_BLOCKED_BY_ADMINISTRATOR" {
		t.Errorf("a page off the list answered %q, want it blocked by the policy", went.ErrorText)
	}

	if _, err := r.Stop(t.Context(), started.Launch, false); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// asksForAPasskey opens page, has it ask, and holds it to a refusal and to the input it is sent after.
func (r *realEngine) asksForAPasskey(t *testing.T, page string) {
	t.Helper()

	session := r.page(t, page)
	r.call(t, session, "Page.bringToFront", nil)

	var state struct {
		Asked  bool    `json:"asked"`
		Clicks int     `json:"clicks"`
		Keys   int     `json:"keys"`
		Out    string  `json:"out"`
		MS     float64 `json:"ms"`
		Framed bool    `json:"framed"`
	}

	// until reads the page's state until done, or fails nothing: what was read last is judged.
	until := func(done func() bool) {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			r.eval(t, session, "state", &state)

			if done() {
				return
			}
		}
	}

	if strings.Contains(page, "#frame-") {
		until(func() bool { return state.Framed })

		if !state.Framed {
			t.Fatal("the frame did not load")
		}
	}

	// CLICKED UNTIL THE PAGE ASKED, and no more: a click sent as a tab comes to the front may reach
	// no page (3 of 12 runs, measured 2026-12-22).
	until(func() bool {
		if !state.Asked {
			r.clickAt(t, session, 50, 20)
			r.eval(t, session, "state", &state)
		}

		return state.Asked
	})

	if !state.Asked {
		t.Fatal("the page never asked")
	}

	// AT ONCE, whatever became of the request: a dialog that closes itself later took these. They
	// are sent once, and what Chrome's dialog takes is never sent on.
	r.clickAt(t, session, 50, 220)
	r.clickAt(t, session, 300, 220)
	r.call(t, session, "Input.dispatchKeyEvent",
		map[string]any{"type": "rawKeyDown", "key": "Backspace", "code": "Backspace", "windowsVirtualKeyCode": 8})

	until(func() bool { return state.Clicks == 1 && state.Keys == 1 && state.Out != "" })

	if state.Clicks != 1 || state.Keys != 1 {
		t.Errorf("after it asked the page was sent %d clicks and %d keys, want 1 of each", state.Clicks, state.Keys)
	}

	// 3 to 13 ms measured; a dialog's own end is seconds away.
	if state.Out != "NotAllowedError" || state.MS > 2000 {
		t.Errorf("the page was told %q after %.0f ms, want NotAllowedError at once", state.Out, state.MS)
	}
}
