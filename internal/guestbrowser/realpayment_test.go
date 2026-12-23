//go:build linux

package guestbrowser

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// A PAYMENT OPENS NO WINDOW (#2452), on the real Chrome: a site whose payment app Chrome would install
// and open is told at once that the method is not supported, its page takes the next click, and it
// still finds PaymentRequest there.
func TestRealChromeOpensNoPaymentWindow(t *testing.T) {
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

	// opened is how often the app's own window was asked for.
	var opened atomic.Int64

	// THE PAYMENT METHOD AND ITS APP, which Chrome with the feature on installs and opens from here.
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		say := func(kind, body string) {
			w.Header().Set("Content-Type", kind)
			_, _ = w.Write([]byte(body)) //nolint:errcheck // a browser gone reads nothing
		}

		switch req.URL.Path {
		case "/window":
			opened.Add(1)
			say("text/html", "<!doctype html>the app's window")
		case "/pay":
			w.Header().Set("Link", `</method.json>; rel="payment-method-manifest"`)
			say("text/plain", "a payment method")
		case "/method.json":
			say("application/json", `{"default_applications":["`+site+`/app.json"],"supported_origins":["`+site+`"]}`)
		case "/app.json":
			say("application/json", `{"name":"Pay","short_name":"Pay","icons":[{"src":"/icon.svg","sizes":"48x48","type":"image/svg+xml"}],`+
				`"serviceworker":{"src":"/app.js","scope":"/"}}`)
		case "/icon.svg":
			say("image/svg+xml", `<svg xmlns="http://www.w3.org/2000/svg" width="48" height="48"><rect width="48" height="48"/></svg>`)
		case "/app.js":
			say("text/javascript", `addEventListener("paymentrequest", (e) => e.respondWith(e.openWindow("/window").then(() => new Promise(() => {}))))`)
		default:
			writeBody(w, "<!doctype html><title>a page</title><button id=go style='position:absolute;left:0;top:0;width:100px;height:60px'>go</button>"+
				"<script>let clicks = 0, said = ''; addEventListener('click', (e) => { if (e.target !== go) clicks++; });"+
				"go.onclick = () => new PaymentRequest([{supportedMethods: '"+site+"/pay'}], {total: {label: 't', amount: {currency: 'USD', value: '1'}}})"+
				".show().then(() => said = 'paid', (e) => said = e.name);</script>")
		}
	}), ReadHeaderTimeout: time.Minute}

	go func() { _ = srv.Serve(l) }() //nolint:errcheck // it ends with the test
	t.Cleanup(func() { _ = srv.Close() })

	// ROOT'S OWN, as the engine asks of its Chrome's path: a Chrome with the feature left on.
	const dir = "/opt/billet-payments"
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	paying := filepath.Join(dir, "chrome")
	// THE LAST --disable-features IS THE ONE CHROME READS.
	if err := forkSafeWriteFile(paying, []byte("#!/bin/sh\nexec "+r.cfg.Chrome+" \"$@\" --disable-features=\n"),
		0o755); err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		chrome, said string
		clicks       int
	}{
		"as launched": {r.cfg.Chrome, "NotSupportedError", 1},
		// THE SAME SITE OPENS THE WINDOW, which takes the click, where Chrome may install its app.
		"with the feature": {paying, "", 0},
	} {
		for mode, id := range map[string]Identity{"headful": desktopIdentity(), "headless": headless(desktopIdentity())} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				r.cfg.Chrome = c.chrome
				if err := os.WriteFile(r.hardened, proofOf(c.chrome), 0o644); err != nil {
					t.Fatal(err)
				}

				started, err := r.Start(t.Context(), r.learned(t, id), false, nil, false, nil)
				if err != nil {
					t.Fatal(err)
				}

				defer func() { _, _ = r.Stop(t.Context(), started.Launch, false) }() //nolint:errcheck // the test's end

				windows := opened.Load()
				session := r.page(t, site+"/")
				r.call(t, session, "Page.bringToFront", nil)
				r.eval(t, session, "new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(() => "+
					"setTimeout(() => done(true), 200))))", new(bool))

				for _, x := range []int{50, 400} {
					for _, kind := range []string{"mousePressed", "mouseReleased"} {
						r.call(t, session, "Input.dispatchMouseEvent",
							map[string]any{"type": kind, "x": x, "y": 30, "button": "left", "clickCount": 1})
					}

					time.Sleep(2 * time.Second)
				}

				var got struct {
					Said, Type string
					Clicks     int
				}

				r.eval(t, session, "({Said: said, Type: typeof PaymentRequest, Clicks: clicks})", &got)

				if got.Said != c.said || got.Type != "function" || got.Clicks != c.clicks {
					t.Errorf("the site was told %+v, want %q and its page %d clicks", got, c.said, c.clicks)
				}

				if n := opened.Load() - windows; (n > 0) != (c.said == "") {
					t.Errorf("the app's window opened %d times", n)
				}
			})
		}
	}
}
