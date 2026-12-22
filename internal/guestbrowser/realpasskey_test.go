//go:build linux

package guestbrowser

import (
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// passkeyPage asks for what its hash names when its button is clicked, in a frame of another
// origin for a hash that begins "frame-", and says what became of it and of the input it was sent.
const passkeyPage = `<!doctype html><title>passkey</title><body style="margin:0">
<button id=ask style="position:absolute;left:0;top:0;width:100px;height:40px">ask</button>
<button id=other style="position:absolute;left:0;top:200px;width:100px;height:40px">other</button>
<input id=field style="position:absolute;left:200px;top:200px;width:200px;height:40px">
<script>
const state = {asked: 0, clicks: 0, keys: 0, out: ""}, what = location.hash.slice(1), rp = location.hostname;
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
addEventListener("keydown", () => state.keys++);
ask.onclick = () => {
  if (state.asked++) return;
  asks[what]().then(() => "satisfied", (e) => e.name)
    .then((o) => { state.out = o; if (parent !== window) parent.postMessage(o, "*"); });
};
if (what.startsWith("frame-")) {
  const f = document.createElement("iframe");
  f.allow = "publickey-credentials-get *; publickey-credentials-create *";
  f.style = "position:absolute;left:0;top:0;width:150px;height:60px;border:0;background:white";
  f.onload = () => state.framed = true;
  f.src = "http://framed.localhost:" + location.port + "/#" + what.slice(6);
  document.body.append(f);
  addEventListener("message", (e) => state.out = e.data);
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

	go func() {
		if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the passkey site: %v", err)
		}
	}()

	t.Cleanup(func() { _ = srv.Close() })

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

// asksForAPasskey opens url, has it ask, and holds it to a refusal and to the input it is sent after.
func (r *realEngine) asksForAPasskey(t *testing.T, url string) {
	t.Helper()

	session := r.page(t, url)
	r.call(t, session, "Page.bringToFront", nil)

	var state struct {
		Asked  int    `json:"asked"`
		Clicks int    `json:"clicks"`
		Keys   int    `json:"keys"`
		Out    string `json:"out"`
		Framed bool   `json:"framed"`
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

	if strings.Contains(url, "#frame-") {
		until(func() bool { return state.Framed })

		if !state.Framed {
			t.Fatal("the frame did not load")
		}
	}

	// CLICKED UNTIL THE PAGE ASKED, which it does once: a click sent as a tab comes to the front may
	// reach no page (3 of 12 runs, measured 2026-12-22).
	until(func() bool {
		if state.Out == "" {
			r.clickAt(t, session, 50, 20)
		}

		return state.Out != ""
	})

	if state.Out != "NotAllowedError" {
		t.Errorf("the page, which asked %d times, was told %q, want NotAllowedError", state.Asked, state.Out)
	}

	r.clickAt(t, session, 50, 220)
	r.clickAt(t, session, 300, 220)
	r.call(t, session, "Input.dispatchKeyEvent",
		map[string]any{"type": "rawKeyDown", "key": "Backspace", "code": "Backspace", "windowsVirtualKeyCode": 8})

	until(func() bool { return state.Clicks == 1 && state.Keys == 1 })

	if state.Clicks != 1 || state.Keys != 1 {
		t.Errorf("after the request the page was sent %d clicks and %d keys, want 1 of each", state.Clicks, state.Keys)
	}
}
