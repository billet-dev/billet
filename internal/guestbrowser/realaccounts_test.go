//go:build linux

package guestbrowser

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A PERSON CHOOSES THE ACCOUNT A SITE SIGNS THEM IN WITH THROUGH THE LIVE VIEW (FedCM, #2452), on the
// real Chrome: the site is given the account chosen, or none, and its page takes input again; and an
// application that chooses over CDP goes on doing so.
func TestRealChromesAccountsAreChosenThroughTheLiveView(t *testing.T) {
	r := newRealEngine(t)

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	site := "http://localhost:" + port

	// THE SITE AND THE PROVIDER are one server, which gives account 1 a token and refuses account 2.
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if o := req.Header.Get("Origin"); o != "" {
			w.Header().Set("Access-Control-Allow-Origin", o)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}

		answers := map[string]string{
			"/.well-known/web-identity": `{"provider_urls":["` + site + `/fedcm.json"]}`,
			"/fedcm.json": `{"accounts_endpoint":"/accounts","client_metadata_endpoint":"/client",` +
				`"id_assertion_endpoint":"/token","login_url":"/login"}`,
			"/client": `{}`,
			"/accounts": `{"accounts":[{"id":"1","name":"One","email":"one@b.example","approved_clients":[]},` +
				`{"id":"2","name":"Two","email":"two@b.example","approved_clients":[]}]}`,
			"/token": `{"token":"for ` + req.PostFormValue("account_id") + `"}`,
		}

		if a, ok := answers[req.URL.Path]; ok {
			w.Header().Set("Content-Type", "application/json")

			if req.PostFormValue("account_id") == "2" {
				w.WriteHeader(http.StatusForbidden)

				a = `{"error":{"code":"access_denied"}}`
			}

			_, _ = w.Write([]byte(a)) //nolint:errcheck // a browser gone reads nothing

			return
		}

		w.Header().Set("Set-Login", "logged-in")
		writeBody(w, "<!doctype html><title>a page</title><button id=go style='position:absolute;left:0;top:0;width:100px;height:60px'>go</button>"+
			"<script>let clicks = 0, said = '', mode = 'active';"+
			"const ask = () => navigator.credentials.get({identity: {mode, providers: [{configURL: '"+site+"/fedcm.json', clientId: '1', nonce: 'n'}]}})"+
			".then((v) => 'token ' + v.token, (e) => e.name).then((v) => { (parent === window ? window : parent).postMessage(v, '*') });"+
			"addEventListener('message', (e) => { said = e.data });"+
			"go.onclick = ask; addEventListener('click', (e) => { if (e.target !== go) clicks++; });</script>")
	}), ReadHeaderTimeout: time.Minute}

	go func() { _ = srv.Serve(l) }() //nolint:errcheck // it ends with the test
	t.Cleanup(func() { _ = srv.Close() })

	for name, id := range map[string]Identity{"headful": desktopIdentity(), "headless": headless(desktopIdentity())} {
		t.Run(name, func(t *testing.T) {
			started, err := r.Start(t.Context(), r.learned(t, id), false, nil, false, nil)
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _, _ = r.Stop(t.Context(), started.Launch, false) }() //nolint:errcheck // the test's end

			h := r.cur.hub

			open := func(t *testing.T) (string, *viewer) {
				t.Helper()

				session := r.page(t, site+"/")
				holder, _ := h.join(true)

				r.call(t, session, "Page.bringToFront", nil)
				r.eval(t, session, "new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(() => "+
					"setTimeout(() => done(true), 200))))", new(bool))

				return session, holder
			}

			clickAt := func(t *testing.T, session string, x, y int) {
				t.Helper()

				for _, kind := range []string{"mousePressed", "mouseReleased"} {
					r.call(t, session, "Input.dispatchMouseEvent",
						map[string]any{"type": kind, "x": x, "y": y, "button": "left", "clickCount": 1})
				}
			}
			click := func(t *testing.T, session string, x int) { t.Helper(); clickAt(t, session, x, 30) }

			// told waits for what v is told of kind, or of none for "".
			told := func(t *testing.T, v *viewer, kind string) toldDialog {
				t.Helper()

				for end := time.After(10 * time.Second); ; {
					select {
					case msg := <-v.dialog:
						var m struct {
							Dialog *toldDialog `json:"dialog"`
						}

						if err := json.Unmarshal(msg[5:], &m); err != nil {
							t.Fatal(err)
						}

						if m.Dialog == nil && kind == "" {
							return toldDialog{}
						}

						if m.Dialog != nil && m.Dialog.Type == kind {
							return *m.Dialog
						}
					case <-end:
						t.Fatalf("the holder was never told %q", kind)
					}
				}
			}

			answer := func(t *testing.T, v *viewer, d toldDialog, accept bool, account any) {
				t.Helper()
				h.answerDialog(t.Context(), v, mustJSON(map[string]any{"page": d.Page, "id": d.ID, "accept": accept, "account": account}))
			}

			// ends waits for the site to be answered want, then clicks its page once more.
			ends := func(t *testing.T, session, want string) {
				t.Helper()

				var said string

				for end := time.Now().Add(15 * time.Second); said == ""; time.Sleep(20 * time.Millisecond) {
					if time.Now().After(end) {
						t.Fatal("the site was never answered")
					}

					r.eval(t, session, "said", &said)
				}

				click(t, session, 400)

				var clicks int

				r.eval(t, session, "new Promise((done) => setTimeout(() => done(clicks), 200))", &clicks)

				if said != want || clicks != 1 {
					t.Errorf("the site was answered %q and its page took %d clicks, want %q and 1", said, clicks, want)
				}
			}

			t.Run("chosen", func(t *testing.T) {
				session, holder := open(t)
				click(t, session, 50)

				d := told(t, holder, kindAccounts)
				if len(d.Accounts) != 2 || d.Accounts[0] != (toldAccount{Name: "One", Email: "one@b.example", Provider: "localhost:" + port, New: true}) ||
					!strings.Contains(d.Message, "localhost") {
					t.Errorf("the holder was offered %+v", d)
				}

				answer(t, holder, d, true, 0)
				told(t, holder, "")
				ends(t, session, "token for 1")
			})

			t.Run("cancelled", func(t *testing.T) {
				session, holder := open(t)
				click(t, session, 50)
				answer(t, holder, told(t, holder, kindAccounts), false, nil)
				told(t, holder, "")
				ends(t, session, "NetworkError")
			})

			t.Run("refused by the provider", func(t *testing.T) {
				session, holder := open(t)
				click(t, session, 50)
				answer(t, holder, told(t, holder, kindAccounts), true, 1)
				answer(t, holder, told(t, holder, kindAccountError), true, nil)
				told(t, holder, "")
				ends(t, session, "IdentityCredentialError")
			})

			t.Run("its page left", func(t *testing.T) {
				session, holder := open(t)
				click(t, session, 50)
				told(t, holder, kindAccounts)
				r.navigate(t, session, site+"/another")
				told(t, holder, "")
			})

			// A FRAME'S, of the page's own site and of another.
			for of, address := range map[string]string{"a frame's": site, "a frame's of another site": "http://127.0.0.1:" + port} {
				t.Run(of, func(t *testing.T) {
					session, holder := open(t)
					r.eval(t, session, "new Promise((done) => { const f = document.createElement('iframe'); f.allow = 'identity-credentials-get'; "+
						"f.style = 'position:absolute;left:300px;top:100px;width:300px;height:150px'; f.src = '"+address+"/'; f.onload = () => setTimeout(() => done(true), 1000); document.body.append(f); globalThis.f = f })", new(bool))
					clickAt(t, session, 350, 130)
					answer(t, holder, told(t, holder, kindAccounts), true, 0)
					told(t, holder, "")
					ends(t, session, "token for 1")
				})
			}

			// ANOTHER CLIENT IS TOLD OF IT TOO, under an id of its own, and its answer closes the person's.
			t.Run("an application's", func(t *testing.T) {
				session, holder := open(t)
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)

				defer cancel()

				var target struct {
					Info struct {
						ID string `json:"targetId"`
					} `json:"targetInfo"`
				}

				var app struct {
					Session string `json:"sessionId"`
				}

				if err := r.cur.cdp.Call(ctx, session, "Target.getTargetInfo", nil, &target); err != nil {
					t.Fatal(err)
				}

				if err := r.cur.cdp.Call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": target.Info.ID, "flatten": true}, &app); err != nil {
					t.Fatal(err)
				}

				r.call(t, app.Session, "FedCm.enable", nil)
				click(t, session, 50)
				told(t, holder, kindAccounts)

				var theirs *accountAsk

				for end := time.Now().Add(10 * time.Second); theirs == nil; time.Sleep(10 * time.Millisecond) {
					if time.Now().After(end) {
						t.Fatal("the application was not told")
					}

					h.mu.Lock()
					theirs = h.accounts[app.Session]
					h.mu.Unlock()
				}

				r.call(t, app.Session, "FedCm.selectAccount", map[string]any{"dialogId": theirs.chrome, "accountIndex": 0})
				told(t, holder, "")
				ends(t, session, "token for 1")
			})
		})
	}
}
