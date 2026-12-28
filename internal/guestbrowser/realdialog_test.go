//go:build linux

package guestbrowser

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"testing"
	"time"
)

// A PERSON ANSWERS A PAGE'S OWN DIALOGS THROUGH THE LIVE VIEW (#2452), each kind there is, on the
// real Chrome: the page's script goes on with the answer and the page takes input again. Printing
// and sharing the screen are refused at once, with an application's own PDF and picture of the page
// still made.
func TestRealChromesDialogsAreAnsweredThroughTheLiveView(t *testing.T) {
	r := newRealEngine(t)

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/asks" {
			writeBody(w, "<!doctype html><title>asks</title><script>alert('before anything'); document.title = 'went on'</script>")

			return
		}

		if req.URL.Path == "/auth" {
			w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		if req.URL.Path == "/left" {
			writeBody(w, "<!doctype html><title>left</title>")

			return
		}

		writeBody(w, "<!doctype html><title>a page</title><button id=go style='position:absolute;left:0;top:0;width:100px;height:60px'>go</button>"+
			"<script>let clicks = 0, said = '', what = () => {};"+
			"go.onclick = () => what(); addEventListener('click', (e) => { if (e.target !== go) clicks++; });</script>")
	}), ReadHeaderTimeout: time.Minute}

	go func() { _ = srv.Serve(l) }() //nolint:errcheck // it ends with the test
	t.Cleanup(func() { _ = srv.Close() })

	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	address := "http://localhost:" + port + "/"

	for name, id := range map[string]Identity{"headful": desktopIdentity(), "headless": headless(desktopIdentity())} {
		t.Run(name, func(t *testing.T) {
			started, err := r.Start(t.Context(), r.learned(t, id), false, nil, false, nil)
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _, _ = r.Stop(t.Context(), started.Launch, false) }() //nolint:errcheck // the test's end

			h := r.cur.hub
			holder, _ := h.join(true)

			// click is the holder's own, through the live view, once the page is shown to it, which is when
			// it began: a page's first frame may be held as long as firstFrameCap.
			click := func(session string, x int) time.Time {
				t.Helper()

				for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
					h.mu.Lock()
					p, ok := h.castingLocked()
					h.mu.Unlock()

					if ok && p.session == session && p.shown {
						began := time.Now()

						for _, kind := range []string{"mousePressed", "mouseReleased"} {
							h.dispatch(t.Context(), holder, inputTarget{p.target, p.doc}, "Input.dispatchMouseEvent",
								map[string]any{"type": kind, "x": x, "y": 30, "button": "left", "clickCount": 1})
						}

						return began
					}

					if time.Now().After(end) {
						t.Fatal("the page was never shown")
					}
				}
			}

			// opened waits for the dialog the holder is told of, or for none.
			opened := func(want bool) dialogAnswer {
				t.Helper()

				for end := time.After(10 * time.Second); ; {
					select {
					case msg := <-holder.dialog:
						var told struct {
							Dialog *struct {
								Page string `json:"page"`
								ID   uint64 `json:"id"`
							} `json:"dialog"`
						}

						if err := json.Unmarshal(msg[5:], &told); err != nil {
							t.Fatal(err)
						}

						if want && told.Dialog != nil {
							return dialogAnswer{Page: told.Dialog.Page, ID: told.Dialog.ID}
						}

						if !want && told.Dialog == nil {
							return dialogAnswer{}
						}
					case <-end:
						t.Fatalf("the holder was never told a dialog is open: %v", want)
					}
				}
			}

			for _, c := range []struct {
				name, does, want string
				accept           bool
				text             string
			}{
				{"alert", "alert('hello'); said = 'went on'", "went on", true, ""},
				{"confirm accepted", "said = String(confirm('sure?'))", "true", true, ""},
				{"confirm refused", "said = String(confirm('sure?'))", "false", false, ""},
				{"prompt", "said = String(prompt('name?', 'x'))", "typed", true, "typed"},
				{"prompt refused", "said = String(prompt('name?', 'x'))", "null", false, "typed"},
				{"stay", "onbeforeunload = (e) => e.preventDefault(); location.href = '/left'; said = 'asked'", "asked", false, ""},
			} {
				t.Run(c.name, func(t *testing.T) {
					session := r.page(t, address)
					if err := r.cur.cdp.Call(t.Context(), session, "Page.bringToFront", nil, nil); err != nil {
						t.Fatal(err)
					}

					r.eval(t, session, "(what = () => { "+c.does+" }, true)", new(bool))
					began := click(session, 50)

					a := opened(true)
					a.Accept, a.Text = &c.accept, c.text
					h.answerDialog(t.Context(), holder, mustJSON(a))
					opened(false)

					if took := time.Since(began); took > 2*time.Second {
						t.Errorf("the dialog was opened and answered in %v", took)
					}

					click(session, 400)

					var got struct {
						Said   string
						Clicks int
					}

					r.eval(t, session, "({Said: said, Clicks: clicks})", &got)

					if got.Said != c.want || got.Clicks != 1 {
						t.Errorf("the page went on with %+v, want %q and one click", got, c.want)
					}
				})
			}

			t.Run("leave", func(t *testing.T) {
				session := r.page(t, address)
				if err := r.cur.cdp.Call(t.Context(), session, "Page.bringToFront", nil, nil); err != nil {
					t.Fatal(err)
				}

				r.eval(t, session, "(what = () => { onbeforeunload = (e) => e.preventDefault(); location.href = '/left' }, true)", new(bool))
				click(session, 50)

				a := opened(true)
				a.Accept = new(bool)
				*a.Accept = true
				h.answerDialog(t.Context(), holder, mustJSON(a))
				opened(false)

				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()

				if err := awaitReady(ctx, r.cur.cdp, session, address+"left"); err != nil {
					t.Fatalf("the page was not left: %v", err)
				}
			})

			t.Run("a new page's first script", func(t *testing.T) {
				session := r.page(t, address)
				if err := r.cur.cdp.Call(t.Context(), session, "Page.bringToFront", nil, nil); err != nil {
					t.Fatal(err)
				}

				r.eval(t, session, "(what = () => { said = String(!!open('/asks')) }, true)", new(bool))
				click(session, 50)

				a := opened(true)
				a.Accept = new(bool)
				h.answerDialog(t.Context(), holder, mustJSON(a))
				opened(false)
			})

			// A HEADLESS CHROME OPENS NO SIGN-IN WINDOW. The location prompt takes the page's focus and
			// none of its input, so it is no window to warn of.
			t.Run("clicks a window takes", func(t *testing.T) {
				if name == "headless" {
					t.Skip("a headless Chrome opens no window")
				}

				for _, c := range []struct {
					does string
					lost bool
				}{
					{"navigator.geolocation.getCurrentPosition(() => {})", false},
					{"fetch('/auth')", true},
				} {
					session := r.page(t, address)
					if err := r.cur.cdp.Call(t.Context(), session, "Page.bringToFront", nil, nil); err != nil {
						t.Fatal(err)
					}

					r.eval(t, session, "(what = () => { "+c.does+" }, true)", new(bool))
					click(session, 50)

					away := func() bool {
						h.mu.Lock()
						defer h.mu.Unlock()

						return h.presses.away
					}

					for end := time.Now().Add(10 * time.Second); !away(); time.Sleep(20 * time.Millisecond) {
						if time.Now().After(end) {
							t.Fatalf("%s: the page never lost focus", c.does)
						}
					}

					click(session, 400)
					time.Sleep(unheardAfter + 3*focusEvery)

					h.mu.Lock()
					lost := h.focus.Unheard
					h.mu.Unlock()

					var clicks int

					r.eval(t, session, "clicks", &clicks)

					if lost != c.lost || (clicks == 0) != c.lost {
						t.Errorf("%s: told lost %v after the page saw %d clicks, want lost %v", c.does, lost, clicks, c.lost)
					}
				}
			})

			t.Run("print and screen sharing", func(t *testing.T) {
				session := r.page(t, address)
				if err := r.cur.cdp.Call(t.Context(), session, "Page.bringToFront", nil, nil); err != nil {
					t.Fatal(err)
				}

				for _, does := range []string{"print(); said = 'done'",
					"navigator.mediaDevices.getDisplayMedia().then(() => said = 'shared', (e) => said = e.name === 'NotAllowedError' ? 'done' : e.name)"} {
					r.eval(t, session, "(clicks = 0, said = '', what = () => { "+does+" }, true)", new(bool))
					click(session, 50)
					time.Sleep(time.Second)
					click(session, 400)

					var got struct {
						Said   string
						Clicks int
					}

					r.eval(t, session, "({Said: said, Clicks: clicks})", &got)

					if got.Said != "done" || got.Clicks != 1 {
						t.Errorf("%s: %+v, want it refused and the click taken", does, got)
					}
				}

				// ON A PAGE OF ITS OWN: one whose script printed refuses it in a headless Chrome, whatever
				// the policy (measured 2026-12-22).
				session = r.page(t, address)

				for _, method := range []string{"Page.printToPDF", "Page.captureScreenshot"} {
					var made struct {
						Data string `json:"data"`
					}

					if err := r.cur.cdp.Call(t.Context(), session, method, nil, &made); err != nil || made.Data == "" {
						t.Errorf("%s made %d bytes: %v", method, len(made.Data), err)
					}
				}
			})
		})
	}
}
