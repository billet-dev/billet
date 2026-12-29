//go:build linux

package guestbrowser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A FRAME OF ANOTHER SITE IS THE SIZE ITS PAGE GAVE IT, AND WHAT IS PRESSED IN IT IS WHAT IS HIT, on a phone at
// scale 1 too: a sign-in in one, low enough that a tap placed at another scale would miss its field, is pressed and
// tapped through the live view's own port, and typed in. A phone at any other scale is not so from Chrome 159 on
// (#2757): Chrome gives such a frame its size divided by the scale.
func TestRealChromeHitsWhatIsPressedInAnotherSitesFrame(t *testing.T) {
	phone := compactUTC()
	phone.Scale = 1

	desktop := func(width, height int, scale float64) Identity {
		id := withLanguages(desktopIdentity(), "en-US", "en")
		id.Screen, id.Window, id.Scale = Size{Width: 1920, Height: 1080}, Size{Width: width, Height: height}, scale

		return id
	}

	for name, id := range map[string]Identity{
		"headful phone":                phone,
		"headless phone":               headless(phone),
		"headful desktop at 1":         desktop(1280, 800, 1),
		"headful desktop at 1.25":      withLanguages(desktopIdentity(), "en-US", "en"),
		"headful desktop at 1.5":       desktop(1280, 800, 1.5),
		"headful narrow desktop at 2":  desktop(500, 960, 2),
		"headless desktop at 1.5":      headless(desktop(1280, 800, 1.5)),
		"headless narrow desktop at 2": headless(desktop(500, 960, 2)),
	} {
		t.Run(name, func(t *testing.T) {
			r := newRealEngine(t)
			addrs := serveReal(t, r)

			inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				writeBody(w, `<!doctype html><body style="margin:0"><input id=high type=password style="margin:0;position:absolute;left:0;top:0">
<input id=low type=password style="margin:0;position:absolute;left:0;bottom:0"><script>
const say = (hit) => parent.postMessage({ wide: innerWidth, tall: innerHeight, scale: devicePixelRatio, focused: document.hasFocus(), hit, high: high.value, low: low.value }, '*');
addEventListener('pointerdown', (e) => say(e.target.id || 'beside it'), true);
oninput = onfocus = onblur = () => say('');
onresize = () => say('');
say('');</script>`)
			}))
			t.Cleanup(inner.Close)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				writeBody(w, `<!doctype html><meta name=viewport content="width=device-width"><body style="margin:0">
<iframe id=other style="display:block;border:0;width:300px;height:calc(100vh - 60px)" src="`+strings.Replace(inner.URL, "127.0.0.1", "localhost", 1)+`"></iframe>
<input id=own><script>let said = [], last = {}; onmessage = (e) => { last = e.data; if (last.hit) said.push(last.hit); };</script>`)
			}))
			t.Cleanup(srv.Close)

			if _, err := Start(t.Context(), dial(t, addrs["control"]), r.learned(t, id), nil, 0); err != nil {
				t.Fatalf("Start: %v", err)
			}

			session := r.page(t, srv.URL)

			until := func(what, js string) {
				t.Helper()

				for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
					var yes bool

					r.eval(t, session, js, &yes)

					if yes {
						return
					}

					if time.Now().After(end) {
						var got string

						r.eval(t, session, `JSON.stringify([last, said, other.contentDocument && 'the same process'])`, &got)
						t.Fatalf("never: %s; the frame said %s", what, got)
					}
				}
			}

			// ITS OWN PROCESS, or the test would prove nothing.
			until("a frame of another site, of the size and scale its page gives it",
				`!other.contentDocument && last.wide === 300 && last.tall === innerHeight - 60 && last.scale === devicePixelRatio`)

			input := dial(t, addrs["input"])
			admit(t, input)

			frames := make(chan frameMeta, 1)

			go func() {
				for {
					kind, payload, err := readLiveFrame(input, maxEngineFrame)
					if err != nil {
						return
					}

					if meta, ok := metaOf(payload); kind == kindFrame && ok {
						select {
						case frames <- meta:
						default:
						}
					}
				}
			}()

			var meta frameMeta

			select {
			case meta = <-frames:
			case <-time.After(30 * time.Second):
				t.Fatal("no picture of the page came")
			}

			time.Sleep(4 * firstPaintMargin)

			put := func(kind byte, p map[string]any) {
				t.Helper()

				p["page"], p["doc"] = meta.Page, meta.Doc

				b, err := json.Marshal(p)
				if err != nil {
					t.Fatal(err)
				}

				if err := writeLiveFrame(input, kind, b); err != nil {
					t.Fatal(err)
				}
			}

			for _, field := range []string{"high", "low"} {
				var at [2]float64

				r.eval(t, session, fmt.Sprintf(`(() => { const b = other.getBoundingClientRect();
  return [b.left + 40, %q === 'high' ? b.top + 10 : b.bottom - 10]; })()`, field), &at)

				for i, how := range []string{"tapped", "pressed"} {
					// ELSEWHERE FIRST, so that each puts the focus there itself.
					r.eval(t, session, `(own.focus(), true)`, new(bool))
					// AND HEARD BY THE FRAME: pressed before it is, the field is focused already as its frame sees it,
					// and nothing moves the page's focus to it.
					until("the frame without the focus", `document.activeElement === own && !last.focused`)
					r.eval(t, session, `(said = [], true)`, new(bool))

					if how == "tapped" {
						put(kindTouch, map[string]any{"type": "start", "points": []any{map[string]any{"x": at[0], "y": at[1], "id": 0}}})
						put(kindTouch, map[string]any{"type": "end", "points": []any{}})
					} else {
						put(kindPointer, map[string]any{"type": "down", "x": at[0], "y": at[1], "button": "left", "buttons": 1, "clicks": 1})
						put(kindPointer, map[string]any{"type": "up", "x": at[0], "y": at[1], "button": "left", "buttons": 0, "clicks": 1})
					}

					until("the "+field+" field "+how, fmt.Sprintf(`said[0] === %q && document.activeElement === other`, field))
					// THE FOCUS WITHIN THE FRAME follows its page's.
					time.Sleep(300 * time.Millisecond)
					put(kindText, map[string]any{"text": "x"})
					until("the "+field+" field typed in once "+how,
						fmt.Sprintf(`last[%q] === %q`, field, strings.Repeat("x", i+1)))
				}
			}
		})
	}
}
