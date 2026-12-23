//go:build linux

package guestbrowser

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A LINK TO ANOTHER APP OPENS NO WINDOW AND STARTS NO PROGRAM (#2452, #2496), on the real Chrome, in
// a launch held to a list of hosts and in one that is not: the page stays where it was and takes the
// next click, and nothing was started for the link.
func TestRealChromeOpensNothingForALinkToAnotherApp(t *testing.T) {
	r := newRealEngine(t)

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeBody(w, "<!doctype html><title>a page</title><a id=go style='position:absolute;left:0;top:0;width:100px;height:60px'>go</a>"+
			"<script>let clicks = 0, went = 0; addEventListener('click', (e) => { if (e.target === go) went++; else clicks++; });</script>")
	}), ReadHeaderTimeout: time.Minute}

	go func() { _ = srv.Serve(l) }() //nolint:errcheck // it ends with the test
	t.Cleanup(func() { _ = srv.Close() })

	// THE ENGINE'S OWN PAGE'S ORIGIN, which a launch held to a list may open as well.
	address := "http://" + l.Addr().String() + "/"

	// THE PROGRAM CHROME LOOKS FOR, where a PATH finds it, which leaves a mark however soon it ends.
	marks := filepath.Join(t.TempDir(), "marks")
	if err := os.Mkdir(marks, 0o755); err != nil {
		t.Fatal(err)
	}

	// THE BROWSER ACCOUNT WRITES THERE and passes what is above it, which stays root's to write.
	for dir, mode := range map[string]os.FileMode{marks: 0o777, filepath.Dir(marks): 0o755, filepath.Dir(filepath.Dir(marks)): 0o755} {
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
	}

	const opener = "/usr/local/bin/xdg-open"
	if _, err := os.Lstat(opener); !os.IsNotExist(err) {
		t.Fatalf("%s is there already (%v)", opener, err)
	}

	if err := forkSafeWriteFile(opener, []byte("#!/bin/sh\n/usr/bin/mktemp '"+marks+"/XXXXXXXX' > /dev/null\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Remove(opener) })

	started := func() int {
		time.Sleep(1500 * time.Millisecond)

		found, err := os.ReadDir(marks)
		if err != nil {
			t.Fatal(err)
		}

		for _, f := range found {
			if err := os.Remove(filepath.Join(marks, f.Name())); err != nil {
				t.Fatal(err)
			}
		}

		return len(found)
	}

	// ROOT'S OWN, as the engine asks of its Chrome's path: a Chrome whose PATH finds programs.
	const dir = "/opt/billet-applink"
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	finding := filepath.Join(dir, "chrome")
	if err := forkSafeWriteFile(finding, []byte("#!/bin/sh\nPATH=/usr/local/bin:/usr/bin:/bin\nexport PATH\nexec "+r.cfg.Chrome+" \"$@\"\n"),
		0o755); err != nil {
		t.Fatal(err)
	}

	shipped := r.cfg.Chrome

	for name, c := range map[string]struct {
		id     Identity
		hosts  []string
		chrome string
		// programs is how many each link starts.
		programs int
	}{
		"headful":          {desktopIdentity(), nil, shipped, 0},
		"headful, listed":  {desktopIdentity(), []string{"a.example"}, shipped, 0},
		"headless":         {headless(desktopIdentity()), nil, shipped, 0},
		"headless, listed": {headless(desktopIdentity()), []string{"a.example"}, shipped, 0},
		// THE CONTROL: the same click starts it where Chrome can find it.
		"headful, finding programs": {desktopIdentity(), nil, finding, 1},
	} {
		t.Run(name, func(t *testing.T) {
			r.cfg.Chrome = c.chrome
			if err := os.WriteFile(r.hardened, proofOf(c.chrome), 0o644); err != nil {
				t.Fatal(err)
			}

			launched, err := r.Start(t.Context(), r.learned(t, c.id), false, c.hosts, false, nil)
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _, _ = r.Stop(t.Context(), launched.Launch, false) }() //nolint:errcheck // the test's end

			// AN APP'S SCHEME IS LET THROUGH AS A SCHEME, NEVER AS A SITE'S NAME: "market:*" would else open
			// every site of a top-level domain to a launch held to a list. The listed host is the control:
			// it is not refused by the filter, only not found.
			if c.hosts != nil {
				session := r.page(t, address)

				blocked := func(url string) bool {
					var went struct {
						ErrorText string `json:"errorText"`
					}

					if err := r.cur.cdp.Call(t.Context(), session, "Page.navigate", map[string]any{"url": url}, &went); err != nil {
						t.Fatal(err)
					}

					return went.ErrorText == "net::ERR_BLOCKED_BY_ADMINISTRATOR"
				}

				if blocked("http://a.example/") {
					t.Error("the listed host is refused")
				}

				for _, scheme := range appSchemes {
					for _, url := range []string{"http://" + scheme + "/", "http://" + scheme + ":8080/", "https://a." + scheme + "/"} {
						if !blocked(url) {
							t.Errorf("%s is let through by the scheme %s", url, scheme)
						}
					}
				}
			}

			for _, link := range []string{"mailto:a@example.com", "zoommtg://x", "tel:123"} {
				session := r.page(t, address)
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)

				if err := r.cur.cdp.Call(ctx, session, "Page.bringToFront", nil, nil); err != nil {
					t.Fatal(err)
				}

				// DRAWN BEFORE IT IS CLICKED: a page takes no press until its first paint.
				r.eval(t, session, "new Promise((done) => { go.href = '"+link+"'; "+
					"requestAnimationFrame(() => requestAnimationFrame(() => setTimeout(() => done(true), 200))) })", new(bool))

				for _, x := range []int{50, 400} {
					for _, kind := range []string{"mousePressed", "mouseReleased"} {
						if err := r.cur.cdp.Call(ctx, session, "Input.dispatchMouseEvent",
							map[string]any{"type": kind, "x": x, "y": 30, "button": "left", "clickCount": 1}, nil); err != nil {
							t.Errorf("%s: a click at %d: %v", link, x, err)
						}
					}

					// ONLY THE LINK'S OWN CLICK, the first, is one that could start a program.
					want := 0
					if x == 50 {
						want = c.programs
					}

					if n := started(); n != want {
						t.Errorf("%s, a click at %d: %d programs started, want %d", link, x, n, want)
					}
				}

				cancel()

				var got struct {
					Href   string
					Clicks int
					Went   int
				}

				r.eval(t, session, "({Href: location.href, Clicks: typeof clicks === 'number' ? clicks : -1, Went: typeof went === 'number' ? went : -1})", &got)

				if got.Href != address || got.Clicks != 1 || got.Went != 1 {
					t.Errorf("%s: the page went on with %+v, want it where it was, the link clicked and one click after", link, got)
				}
			}
		})
	}
}
