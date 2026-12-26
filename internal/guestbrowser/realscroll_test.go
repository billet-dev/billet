//go:build linux

package guestbrowser

import (
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"testing"
	"time"
)

// scrollAddr is the page of these tests' own site.
const scrollAddr = "127.0.0.1:18098"

// scrollPage takes a wheel, a finger, a slider, a drag and drop and a drawn path, and says what it
// was sent. Its main thread is busy for the milliseconds its query asks of each frame, and it takes each
// wheel turn and finger move there, as a page with listeners of its own does.
const scrollPage = `<!doctype html><meta name=viewport content="width=device-width">
<style>body{margin:0;height:200000px;touch-action:pan-y}.at{position:fixed;left:20px;width:300px}
#s{top:20px;height:30px;margin:0}#d{top:80px;width:60px;height:40px;background:#26c}#z{top:140px;height:60px;background:#dfd}
#p{top:220px;height:120px;background:#eee;touch-action:none}</style>
<input id=s class=at type=range min=0 max=1000 value=0><div id=d class=at draggable=true></div><div id=z class=at></div><div id=p class=at></div>
<script>
const busy = +new URLSearchParams(location.search).get("busy");
window.got = {turned: 0, turns: 0, at: 0, path: [], up: 0, dropped: 0, touches: 0, lifts: 0, slid: []};
addEventListener("wheel", (e) => { got.turned += e.deltaY; got.turns++; got.at = Date.now(); }, {passive: false});
addEventListener("touchend", () => got.lifts++);
addEventListener("touchmove", () => { got.touches++; got.at = Date.now(); }, {passive: false});
s.onpointerup = () => got.slid.push(+s.value);
z.ondragover = (e) => e.preventDefault();
z.ondrop = (e) => { e.preventDefault(); got.dropped++; };
d.ondragstart = (e) => e.dataTransfer.setData("text/plain", "x");
p.onpointermove = (e) => { if (e.buttons) got.path.push([e.clientX, e.clientY]); };
p.onpointerup = () => got.up++;
if (busy) (function f() { const t = performance.now(); while (performance.now() - t < busy); requestAnimationFrame(f); })();
</script>`

// A BUSY PAGE'S SCROLL ENDS WITH THE PERSON'S (#2600), and a drag still means what it did, on a real
// Chrome: on a page that keeps up and on one whose main thread is busy, each turn of a wheel is counted and
// the last is there within two seconds of its sending, a slider ends where it was let go, a drag is dropped, and
// a drawn path ends where the finger did, with most of its points on the page that keeps up.
func TestRealChromeJoinsTheInputABusyPageKeepsWaiting(t *testing.T) {
	r := newRealEngine(t)
	addrs := serveReal(t, r)

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", scrollAddr)
	if err != nil {
		t.Fatal(err)
	}

	site := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		writeBody(w, scrollPage)
	})}

	go func() { _ = site.Serve(l) }() //nolint:errcheck // it ends as the test closes it
	t.Cleanup(func() { _ = site.Close() })

	id := desktopIdentity()
	id.Timezone, id.Locale, id.Languages = "UTC", "en-US", []string{"en-US", "en"}
	id = r.learned(t, id)

	if _, err := Start(t.Context(), dial(t, addrs["control"]), id, nil, 0); err != nil {
		t.Fatalf("Start: %v", err)
	}

	session := r.page(t, "http://"+scrollAddr+"/?busy=0")
	input := dial(t, addrs["input"])
	admit(t, input)

	go func() { _, _ = io.Copy(io.Discard, input) }() //nolint:errcheck // only so the engine is never held back

	for _, busy := range []int{0, 90} {
		t.Run(fmt.Sprintf("busy %d ms a frame", busy), func(t *testing.T) {
			r.navigate(t, session, fmt.Sprintf("http://%s/?busy=%d", scrollAddr, busy))

			meta := frameOfTheDocumentNow(t, r, addrs["view"])

			send := func(kind byte, v map[string]any) {
				t.Helper()

				v["page"], v["doc"] = meta.Page, meta.Doc
				if err := writeLiveFrame(input, kind, mustMarshal(t, v)); err != nil {
					t.Fatal(err)
				}
			}

			mouse := func(kind string, x, y float64, buttons int) {
				t.Helper()

				v := map[string]any{"type": kind, "x": x, "y": y, "button": "left", "buttons": buttons}
				if kind != "move" {
					v["clicks"] = 1
				}

				send(kindPointer, v)
			}

			// drag is a person's: sixty moves a second along a line.
			drag := func(x0, y0, x1, y1 float64) {
				t.Helper()

				mouse("move", x0, y0, 0)
				mouse("down", x0, y0, 1)

				for i := 1; i <= 60; i++ {
					time.Sleep(time.Second / 60)

					at := float64(i) / 60
					mouse("move", x0+(x1-x0)*at, y0+(y1-y0)*at, 1)
				}

				mouse("up", x1, y1, 0)
			}

			type got struct {
				Turned  float64      `json:"turned"`
				Turns   int          `json:"turns"`
				At      int64        `json:"at"`
				Path    [][2]float64 `json:"path"`
				Up      int          `json:"up"`
				Dropped int          `json:"dropped"`
				Touches int          `json:"touches"`
				Lifts   int          `json:"lifts"`
				Slid    []float64    `json:"slid"`
			}

			// until reads the page until done, for at most thirty seconds.
			until := func(what string, done func(got) bool) got {
				t.Helper()

				var g got

				for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
					r.eval(t, session, `window.got`, &g)

					if done(g) {
						return g
					}
				}

				t.Errorf("%s: after 30s the page has %+v", what, g)

				return g
			}

			for range 180 {
				time.Sleep(time.Second / 60)
				send(kindPointer, map[string]any{"type": "wheel", "x": 600, "y": 400, "dy": 30})
			}

			last := time.Now()
			g := until("the wheel", func(g got) bool { return math.Abs(g.Turned-180*30) < 1 })
			lag := time.UnixMilli(g.At).Sub(last)
			t.Logf("wheel: %d events for 180 turns, the last %v after it was sent", g.Turns, lag)

			if lag > 2*time.Second {
				t.Errorf("the last turn reached the page %v after it was sent", lag)
			}

			drag(28, 35, 170, 35)
			until("the slider let go where the drag ended", func(g got) bool {
				return len(g.Slid) == 1 && g.Slid[0] > 480 && g.Slid[0] < 520
			})

			drag(40, 230, 300, 330)

			g = until("the drawn path", func(g got) bool { return g.Up == 1 })
			t.Logf("path: %d points of 60 moves", len(g.Path))

			if n := len(g.Path); n == 0 || g.Path[n-1] != [2]float64{300, 330} {
				t.Errorf("the path ends other than where the drag did: %v", g.Path)
			}

			// FEWER THAN WERE SENT EVEN HERE: Chrome gives a page one a frame of its own.
			if busy == 0 && len(g.Path) <= 30 {
				t.Errorf("a page that keeps up was given %d points of 60 moves", len(g.Path))
			}

			drag(50, 100, 150, 170)
			until("the drop", func(g got) bool { return g.Dropped == 1 })

			// A FLICK, judged only to go about as far as the finger, its own distance said: how much
			// further it carries on varies from run to run.
			var from, to float64

			r.eval(t, session, `scrollY`, &from)

			points := func(y float64) []map[string]any { return []map[string]any{{"x": 700, "y": y, "id": 1}} }

			send(kindTouch, map[string]any{"type": "start", "points": points(600)})

			for i := 1; i <= 12; i++ {
				time.Sleep(time.Second / 60)
				send(kindTouch, map[string]any{"type": "move", "points": points(600 - 25*float64(i))})
			}

			send(kindTouch, map[string]any{"type": "end", "points": []map[string]any{}})

			until("the flick's lift", func(g got) bool { return g.Lifts == 1 })

			// SETTLED once it has stood still for a second and a half, a page still busy with it aside.
			settled := 0

			for deadline := time.Now().Add(20 * time.Second); settled < 5 && time.Now().Before(deadline); {
				time.Sleep(300 * time.Millisecond)

				was := to
				r.eval(t, session, `scrollY`, &to)

				settled++
				if to != was || to == from {
					settled = 0
				}
			}

			r.eval(t, session, `window.got`, &g)
			t.Logf("flick: a finger's 300 px scrolled %.0f px, in %d moves", to-from, g.Touches)

			if settled < 5 {
				t.Error("the page had not stood still 20 s after the flick")
			}

			// MEASURED AT 658 TO 694 px; carried on far past that is a flick read wrong.
			if to-from < 250 || to-from > 1500 {
				t.Errorf("a flick of 300 px scrolled %.0f px", to-from)
			}
		})
	}
}

// frameOfTheDocumentNow is a frame's meta of the page's document as it is, once the engine takes input
// for it, which may be after its frame came and sends no other.
func frameOfTheDocumentNow(t *testing.T, r *realEngine, addr string) frameMeta {
	t.Helper()

	view := dial(t, addr)
	defer view.Close()

	h, deadline := r.running(t).hub, time.Now().Add(20*time.Second)

	casting := func() livePage {
		h.mu.Lock()
		defer h.mu.Unlock()

		p, _ := h.castingLocked()

		return p
	}

	if err := view.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}

	for {
		kind, payload, err := readLiveFrame(view, maxEngineFrame)
		if err != nil {
			t.Fatalf("no frame of the page's document: %v", err)
		}

		if kind != kindFrame {
			continue
		}

		meta, _ := parseFrame(t, frameBytes(kind, payload))

		for time.Now().Before(deadline) {
			now := casting()
			if now.doc != meta.Doc {
				break
			}

			if now.shown {
				return meta
			}

			time.Sleep(20 * time.Millisecond)
		}
	}
}
