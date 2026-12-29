//go:build linux

package guestbrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// joinedOn is the engine's sign-in session on page target.
func (h *hub) joinedOn(target string) string {
	h.mu.Lock()
	defer h.mu.Unlock()

	if s := h.signIns[target]; s != nil && len(s.joined) == 1 {
		return s.joined[0]
	}

	return ""
}

// A PERSON SIGNS IN TO A SITE THAT ASKS FOR IT OVER HTTP THROUGH THE LIVE VIEW (#2452), on the real
// Chrome: a page's own, asked again after a wrong password and left at the site's 401 page when it
// is cancelled, a new page's first, and a frame's. No navigation waits for a person, and an
// application that answers sign-ins over CDP goes on being asked, and the person is not.
func TestRealChromesHTTPSignInsAreAnsweredThroughTheLiveView(t *testing.T) {
	r := newRealEngine(t)
	addrs := serveReal(t, r)

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	// copied is Chrome's error page for /empty/auth as another site serves it.
	var copied atomic.Pointer[string]

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if page := copied.Load(); req.URL.Path == "/copy" && page != nil {
			writeBody(w, *page)

			return
		}

		// EACH SIGN-IN IN A DIRECTORY OF ITS OWN: Chrome gives one directory's answer to all it holds.
		if req.URL.Path == "/moved" {
			http.Redirect(w, req, "/cancelled/auth#part", http.StatusFound)

			return
		}

		if !strings.HasSuffix(req.URL.Path, "/auth") {
			writeBody(w, "<!doctype html><title>home</title><p>home</p>")

			return
		}

		if user, password, _ := req.BasicAuth(); user == "someone" && password == "right" {
			writeBody(w, "<!doctype html><title>in</title><p>signed in</p>")

			return
		}

		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Basic realm=%q`, req.URL.Path))
		w.WriteHeader(http.StatusUnauthorized)

		if strings.Contains(req.URL.Path, "/empty/") {
			return
		}

		writeBody(w, "<!doctype html><title>no</title><p>not signed in</p>")
	}), ReadHeaderTimeout: time.Minute}

	go func() { _ = srv.Serve(l) }() //nolint:errcheck // it ends with the test
	t.Cleanup(func() { _ = srv.Close() })

	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	address := "http://localhost:" + port

	for name, id := range map[string]Identity{"headful": desktopIdentity(), "headless": headless(desktopIdentity())} {
		t.Run(name, func(t *testing.T) {
			started, err := r.Start(t.Context(), r.learned(t, id), false, nil, false, nil)
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _, _ = r.Stop(t.Context(), started.Launch, false) }() //nolint:errcheck // the test's end

			h := r.cur.hub

			// reads waits for expr, in session's page, to be want.
			reads := func(t *testing.T, session, expr, want string) {
				t.Helper()

				var got string

				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()

				// REFUSED WHILE ONE PAGE TAKES ANOTHER'S PLACE, it is asked again.
				for err := error(nil); got != want; time.Sleep(20 * time.Millisecond) {
					if ctx.Err() != nil {
						t.Fatalf("%s is %q, want %q: %v", expr, got, want, err)
					}

					err = evaluate(ctx, r.running(t).cdp, session, "String("+expr+")", &got)
				}
			}

			const said = "document.querySelector('p')?.textContent"

			// asked waits for the sign-in v is told of, or for none.
			asked := func(t *testing.T, v *viewer, want bool) toldDialog {
				t.Helper()

				for end := time.After(10 * time.Second); ; {
					select {
					case msg := <-v.dialog:
						var told struct {
							Dialog *toldDialog `json:"dialog"`
						}

						if err := json.Unmarshal(msg[5:], &told); err != nil {
							t.Fatal(err)
						}

						if !want && told.Dialog == nil {
							return toldDialog{}
						}

						if want && told.Dialog != nil {
							if told.Dialog.Type != kindSignIn || told.Dialog.URL != address {
								t.Fatalf("the holder was asked %+v, want a sign-in to %s", told.Dialog, address)
							}

							return *told.Dialog
						}
					case <-end:
						t.Fatalf("the holder was never told a sign-in is asked: %v", want)
					}
				}
			}

			answer := func(t *testing.T, v *viewer, d toldDialog, accept bool, password string) {
				t.Helper()
				h.answerDialog(t.Context(), v, mustJSON(map[string]any{"page": d.Page, "id": d.ID, "accept": accept,
					"text": "", "user": "someone", "password": password}))
			}

			t.Run("a page's own", func(t *testing.T) {
				session := r.page(t, address+"/")
				began := time.Now()

				r.call(t, session, "Page.navigate", map[string]any{"url": address + "/page/auth"})
				reads(t, session, said, "not signed in")
				reads(t, session, "performance.getEntriesByType('navigation')[0].responseStatus", "401")
				reads(t, session, "document.readyState", "complete")

				// NOBODY WATCHES, and the application's navigation is over all the same.
				if took := time.Since(began); took > 2*time.Second {
					t.Errorf("with nobody watching the page took %v to finish", took)
				}

				holder, _ := h.join(true)

				d := asked(t, holder, true)
				if d.Again {
					t.Error("the first sign-in is told as one refused")
				}

				answer(t, holder, d, true, "wrong")

				var again toldDialog
				for again.ID == d.ID || again.ID == 0 {
					again = asked(t, holder, true)
				}

				if !again.Again {
					t.Error("a wrong password is asked for again without saying so")
				}

				answer(t, holder, again, true, "right")
				reads(t, session, said, "signed in")
				asked(t, holder, false)
			})

			// A 401 WITH NO BODY, for which Chrome shows an error page of its own.
			t.Run("an empty page's", func(t *testing.T) {
				session := r.page(t, address+"/")
				holder, _ := h.join(true)

				r.call(t, session, "Page.navigate", map[string]any{"url": address + "/empty/auth#part"})

				d := asked(t, holder, true)
				reads(t, session, "location.protocol", "chrome-error:")
				answer(t, holder, d, true, "wrong")

				var again toldDialog
				for again.ID == d.ID || again.ID == 0 {
					again = asked(t, holder, true)
				}

				if !again.Again {
					t.Error("a wrong password is asked for again without saying so")
				}

				answer(t, holder, again, true, "right")
				reads(t, session, said, "signed in")
				reads(t, session, "location.pathname + location.hash", "/empty/auth#part")
				asked(t, holder, false)

				// AN ERROR PAGE FOR A SITE THAT ANSWERS NOTHING asks nobody.
				r.call(t, session, "Page.navigate", map[string]any{"url": "http://localhost:1/auth"})
				reads(t, session, "location.protocol", "chrome-error:")

				for {
					select {
					case msg := <-holder.dialog:
						if !strings.Contains(string(msg), noDialog) {
							t.Errorf("a page that could not be reached asked %q", msg[5:])
						}

						continue
					default:
					}

					break
				}
			})

			// THE ADDRESS IS CHROME'S WORD, which no page can say: one that is Chrome's own error page to the
			// letter, and names the site it stands for, has nobody asked for that site's sign-in.
			t.Run("a copy of the error page's", func(t *testing.T) {
				session := r.page(t, address+"/")
				holder, _ := h.join(true)

				// unreachable is the address Chrome says session's page stands for.
				unreachable := func() string {
					t.Helper()

					var tree struct {
						FrameTree struct {
							Frame struct {
								UnreachableURL string `json:"unreachableUrl"`
							} `json:"frame"`
						} `json:"frameTree"`
					}

					if err := r.running(t).cdp.Call(t.Context(), session, "Page.getFrameTree", map[string]any{}, &tree); err != nil {
						t.Fatal(err)
					}

					return tree.FrameTree.Frame.UnreachableURL
				}

				r.call(t, session, "Page.navigate", map[string]any{"url": address + "/copied/empty/auth"})
				d := asked(t, holder, true)
				reads(t, session, "location.protocol", "chrome-error:")

				if got := unreachable(); got != address+"/copied/empty/auth" {
					t.Fatalf("the error page stands for %q", got)
				}

				var read struct {
					Result struct {
						Value string `json:"value"`
					} `json:"result"`
				}

				if err := r.running(t).cdp.Call(t.Context(), session, "Runtime.evaluate",
					map[string]any{"expression": "document.documentElement.outerHTML", "returnByValue": true}, &read); err != nil {
					t.Fatal(err)
				}

				page := read.Result.Value

				answer(t, holder, d, false, "")
				asked(t, holder, false)

				if !strings.Contains(page, "localhost") {
					t.Fatal("the error page does not name its site")
				}

				copied.Store(&page)

				other := "http://127.0.0.1:" + port + "/copy"
				r.call(t, session, "Page.navigate", map[string]any{"url": other})
				reads(t, session, "location.href", other)

				for _, act := range []string{
					"0",
					"try { history.pushState(null, '', 'chrome-error://chromewebdata/') } catch {}",
					"document.open(), document.write(" + strconv.Quote("<title>localhost</title>") + "), document.close()",
					"setTimeout(() => { location.href = 'chrome-error://chromewebdata/' })",
					"setTimeout(() => { location.replace('chrome-error://chromewebdata/') })",
				} {
					r.eval(t, session, "(() => { "+act+"; return true })()", new(bool))
					time.Sleep(300 * time.Millisecond)

					if got := unreachable(); got != "" {
						t.Errorf("after %q the page stands for %q", act, got)
					}
				}

				for {
					select {
					case msg := <-holder.dialog:
						if !strings.Contains(string(msg), noDialog) {
							t.Errorf("a copy of the error page had its person asked %q", msg[5:])
						}

						continue
					default:
					}

					break
				}
			})

			t.Run("cancelled", func(t *testing.T) {
				session := r.page(t, address+"/")
				holder, _ := h.join(true)

				r.call(t, session, "Page.navigate", map[string]any{"url": address + "/moved"})

				answer(t, holder, asked(t, holder, true), false, "")
				asked(t, holder, false)
				reads(t, session, said, "not signed in")
			})

			t.Run("a new page's first", func(t *testing.T) {
				session := r.page(t, address+"/")
				holder, _ := h.join(true)

				// AS A PERSON'S CLICK OPENS ONE: Chrome blocks a page's own.
				r.call(t, session, "Runtime.evaluate", map[string]any{"expression": "globalThis.made = open('/new/auth')", "userGesture": true})
				answer(t, holder, asked(t, holder, true), true, "right")
				reads(t, session, "made.document.querySelector('p')?.textContent", "signed in")
			})

			t.Run("a frame's", func(t *testing.T) {
				session := r.page(t, address+"/")
				holder, _ := h.join(true)

				var ok bool

				r.eval(t, session, "(globalThis.f = document.createElement('iframe'), f.src = '/frame/auth', document.body.append(f), true)", &ok)
				answer(t, holder, asked(t, holder, true), true, "right")
				reads(t, session, "f.contentDocument?.querySelector('p')?.textContent", "signed in")

				// ONE WHOSE PAGE IS LEFT is asked no more.
				r.eval(t, session, "(f.src = '/other/auth', true)", &ok)
				asked(t, holder, true)
				r.navigate(t, session, address+"/")
				asked(t, holder, false)
			})

			t.Run("an application's", func(t *testing.T) {
				session := r.page(t, address+"/")
				conn, br := wsDial(t, addrs["cdp"], "/devtools/browser")

				defer func() { _ = conn.Close() }()

				// wait reads until a message says is, and answers what it carries.
				wait := func(is string) json.RawMessage {
					t.Helper()

					if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
						t.Fatal(err)
					}

					for {
						var m struct {
							ID     int             `json:"id"`
							Method string          `json:"method"`
							Params json.RawMessage `json:"params"`
							Result json.RawMessage `json:"result"`
						}

						if err := json.Unmarshal(wsRead(t, br), &m); err != nil {
							t.Fatal(err)
						}

						if m.Method == is {
							return m.Params
						}

						if m.ID != 0 && fmt.Sprint(m.ID) == is {
							return m.Result
						}
					}
				}

				var target, app string

				r.running(t).attachMu.Lock()
				for tid, s := range r.cur.attached {
					if s == session {
						target = tid
					}
				}
				r.cur.attachMu.Unlock()

				wsSend(t, conn, fmt.Sprintf(`{"id":1,"method":"Target.attachToTarget","params":{"targetId":%q,"flatten":true}}`, target))

				var at struct {
					SessionID string `json:"sessionId"`
				}

				if err := json.Unmarshal(wait("1"), &at); err != nil || at.SessionID == "" {
					t.Fatalf("the application was not attached: %v", err)
				}

				app = at.SessionID

				wsSend(t, conn, fmt.Sprintf(`{"id":2,"sessionId":%q,"method":"Fetch.enable","params":{"handleAuthRequests":true}}`, app))
				wait("2")

				// ONCE THE ENGINE'S SESSION IS THE NEWER: joined twice since, one of them begun after.
				seen := []string{h.joinedOn(target)}

				for end := time.Now().Add(10 * time.Second); len(seen) < 3; time.Sleep(20 * time.Millisecond) {
					if at := h.joinedOn(target); at != "" && !slices.Contains(seen, at) {
						seen = append(seen, at)
					}

					if time.Now().After(end) {
						t.Fatal("with an application connected the page was not joined again")
					}
				}

				holder, _ := h.join(true)

				// IT ANSWERS ONLY ONCE THE APPLICATION LETS THE REQUEST GO ON.
				r.eval(t, session, "(setTimeout(() => { location.href = '/application/auth' }), true)", new(bool))

				var p struct {
					RequestID string `json:"requestId"`
				}

				if err := json.Unmarshal(wait("Fetch.requestPaused"), &p); err != nil {
					t.Fatal(err)
				}

				wsSend(t, conn, fmt.Sprintf(`{"id":3,"sessionId":%q,"method":"Fetch.continueRequest","params":{"requestId":%q}}`, app, p.RequestID))

				if err := json.Unmarshal(wait("Fetch.authRequired"), &p); err != nil {
					t.Fatal(err)
				}

				wsSend(t, conn, fmt.Sprintf(`{"id":4,"sessionId":%q,"method":"Fetch.continueWithAuth","params":{"requestId":%q,`+
					`"authChallengeResponse":{"response":"ProvideCredentials","username":"someone","password":"right"}}}`, app, p.RequestID))
				reads(t, session, said, "signed in")

				for {
					select {
					case msg := <-holder.dialog:
						if !strings.Contains(string(msg), noDialog) {
							t.Errorf("the person was asked %q for a sign-in the application answered", msg[5:])
						}

						continue
					default:
					}

					break
				}
			})

			t.Run("back to a page", func(t *testing.T) {
				// CHROME DROPS EVERY PAGE IT KEEPS once, 2 to 3 seconds after it starts, sign-ins taken or not
				// (CacheFlushed, measured 2026-12-22), so one page dropped is tried again.
				for try := 1; ; try++ {
					session := r.page(t, address+"/")

					var ok bool

					r.eval(t, session, "(addEventListener('pageshow', (e) => { globalThis.kept = e.persisted }), true)", &ok)
					r.navigate(t, session, address+"/two")
					r.eval(t, session, "(setTimeout(() => history.back(), 50), true)", &ok)
					reads(t, session, "location.pathname", "/")

					// ONCE IT IS SHOWN, which a page loaded anew is without its listener.
					reads(t, session, "document.readyState", "complete")

					var kept bool

					r.eval(t, session, "!!globalThis.kept", &kept)

					if kept {
						break
					}

					if try == 3 {
						var why string

						r.eval(t, session, "JSON.stringify(performance.getEntriesByType('navigation')[0].notRestoredReasons)", &why)
						t.Fatalf("a page whose sign-ins are taken is never kept for going back: %s", why)
					}
				}
			})
		})
	}

	if strings.Contains(r.logged(), "someone") || strings.Contains(r.logged(), "right") || strings.Contains(r.logged(), "/auth") {
		t.Error("the engine's log names a sign-in")
	}
}
