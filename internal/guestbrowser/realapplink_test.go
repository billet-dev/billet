//go:build linux

package guestbrowser

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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

	// THE CONTROL: a process that lives a tenth of a second is seen.
	control := exec.CommandContext(t.Context(), "/bin/sh", "-c", "sleep 0.1; :", "control:x")
	if err := control.Start(); err != nil {
		t.Fatal(err)
	}

	if len(startedWith(t, "control:x", time.Second)) == 0 {
		t.Fatal("a process started for a link would not be seen")
	}

	if err := control.Wait(); err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		id    Identity
		hosts []string
	}{
		"headful":          {desktopIdentity(), nil},
		"headful, listed":  {desktopIdentity(), []string{"a.example"}},
		"headless":         {headless(desktopIdentity()), nil},
		"headless, listed": {headless(desktopIdentity()), []string{"a.example"}},
	} {
		t.Run(name, func(t *testing.T) {
			started, err := r.Start(t.Context(), r.learned(t, c.id), false, c.hosts, false, nil)
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _, _ = r.Stop(t.Context(), started.Launch, false) }() //nolint:errcheck // the test's end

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

					for _, args := range startedWith(t, link, 1500*time.Millisecond) {
						t.Errorf("%s started %q", link, args)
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

// startedWith is the command line of every process on the host that names word at any moment of
// within, each once.
func startedWith(t *testing.T, word string, within time.Duration) []string {
	t.Helper()

	var found []string

	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		lines, err := filepath.Glob("/proc/[0-9]*/cmdline")
		if err != nil || len(lines) == 0 {
			t.Fatalf("the host's processes could not be read: %v", err)
		}

		for _, line := range lines {
			// A PROCESS THAT ENDED MEANWHILE is none.
			args, err := os.ReadFile(line)
			if err == nil && strings.Contains(string(args), word) && !slices.Contains(found, string(args)) {
				found = append(found, string(args))
			}
		}
	}

	return found
}
