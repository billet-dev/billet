package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/app"
)

// freeLoopback is a loopback address no listener holds now.
func freeLoopback(t *testing.T) string {
	t.Helper()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	return addr
}

// BILLET DEV BROWSERS SERVES AN APPLICATION'S SESSIONS THROUGH THE API A DEPLOYMENT SERVES (#1031),
// with no GitHub and nothing set up: assembled by app.ServeDevBrowsers over a directory of its own,
// its key printed once, its golden built on the local daemon, a session started through the edge
// with that key alone, running Chrome, and released on its container's proof. A second run over
// the same directory keeps its application and golden and mints no key it was not asked for.
func TestDevBrowsersServesASessionThroughTheAPI(t *testing.T) {
	if os.Getenv("BILLET_TEST_DEV_BROWSER") != devBrowserAcceptance {
		t.Skipf("BILLET_TEST_DEV_BROWSER=%s accepts Google's Chrome license for this test's image", devBrowserAcceptance)
	}

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}

	billet := daemonBillet(t)
	dir := t.TempDir()

	var owner string

	// WHAT THE DAEMON HOLDS OF THIS DEPLOYMENT'S GOES WITH THE TEST.
	t.Cleanup(func() {
		if owner == "" {
			return
		}

		for _, args := range []string{
			"docker ps -aq --filter label=sh.billet.dev-browser.owner=" + owner + " | xargs -r docker rm -f",
			"docker images -q --filter label=sh.billet.dev-browser.image=" + owner + " | xargs -r docker rmi -f",
			"docker network ls -q --filter label=sh.billet.dev-browser.network=" + owner + " | xargs -r docker network rm",
		} {
			if out, err := exec.Command("sh", "-c", args).CombinedOutput(); err != nil { //nolint:noctx // a cleanup's own, past t.Context
				t.Errorf("remove what the test left: %v: %s", err, out)
			}
		}
	})

	run := func(newKey bool, billet []byte) (app.DevBrowsersReady, *bytes.Buffer, func()) {
		t.Helper()

		listen := freeLoopback(t)
		readied := make(chan app.DevBrowsersReady, 1)
		done := make(chan error, 1)

		var out bytes.Buffer

		ctx, cancel := context.WithCancel(t.Context())

		go func() {
			done <- app.ServeDevBrowsers(ctx, app.DevBrowsersOptions{Dir: dir, Listen: listen, Owner: "developer",
				Billet: func() ([]byte, error) { return billet, nil }, ChromeAccepted: true, NewKey: newKey,
				Out: &out, Log: testLogger(t), Ready: func(r app.DevBrowsersReady) { readied <- r }})
		}()

		stop := func() {
			cancel()

			if err := <-done; err != nil {
				t.Errorf("billet dev browsers ended with %v", err)
			}
		}

		select {
		case r := <-readied:
			return r, &out, stop
		case err := <-done:
			cancel()
			t.Fatalf("billet dev browsers ended before it served: %v\n%s", err, out.String())
		case <-time.After(25 * time.Minute):
			stop()
			t.Fatal("billet dev browsers did not serve within 25 minutes")
		}

		return app.DevBrowsersReady{}, nil, nil
	}

	ready, _, stop := run(false, billet)

	deployment, err := os.ReadFile(dir + "/server/deployment-id")
	if err == nil {
		owner = strings.TrimSpace(string(deployment))
	}

	if ready.Key == "" || ready.ApplicationID == "" || ready.Golden == "" {
		stop()
		t.Fatalf("the first run served %+v, want an application, its key and a golden", ready)
	}

	key := ready.Key.Reveal()

	// A TRANSPORT OF THE TEST'S OWN, never net/http's shared one another test's server can drop.
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)

	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}

	call := func(method, path string, body any) (int, map[string]any) {
		t.Helper()

		var in io.Reader = http.NoBody
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}

			in = bytes.NewReader(b)
		}

		req, err := http.NewRequestWithContext(t.Context(), method, ready.Origin+path, in)
		if err != nil {
			t.Fatal(err)
		}

		req.Header.Set("Authorization", "Bearer "+key)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		var got map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("read %s %s's answer: %v", method, path, err)
		}

		return resp.StatusCode, got
	}

	code, started := call(http.MethodPost, "/api/v1/browser/sessions", map[string]any{})
	if code != http.StatusCreated && code != http.StatusAccepted && code != http.StatusOK {
		stop()
		t.Fatalf("start a session through the API: %d %v", code, started)
	}

	id, ok := started["id"].(string)
	if !ok || id == "" {
		stop()
		t.Fatalf("the started session names no id: %v", started)
	}

	var state string

	waitUntilWithin(t, 3*time.Minute, "the dev session to run", func() bool {
		code, got := call(http.MethodGet, "/api/v1/browser/sessions/"+id, nil)
		state = stateOf(got)

		if code != http.StatusOK || state == "released" || state == "failed" {
			stop()
			t.Fatalf("the dev session reads %d %v", code, got)
		}

		return state == "running"
	})

	if code, got := call(http.MethodPost, "/api/v1/browser/sessions/"+id+"/release", nil); code >= 300 {
		stop()
		t.Fatalf("release the dev session: %d %v", code, got)
	}

	waitUntilWithin(t, 3*time.Minute, "the dev session to be released", func() bool {
		_, got := call(http.MethodGet, "/api/v1/browser/sessions/"+id, nil)

		return stateOf(got) == "released"
	})

	// A SESSION NAMING ALLOWED HOSTS RUNS, behind the command's own gateway (#1031): placed on its node,
	// which the plane counts as enforcing its list only where that gateway is served.
	code, listed := call(http.MethodPost, "/api/v1/browser/sessions", map[string]any{"allowed_hosts": []string{"example.com"}})
	if code != http.StatusCreated && code != http.StatusAccepted && code != http.StatusOK {
		stop()
		t.Fatalf("start a session naming allowed hosts through the API: %d %v", code, listed)
	}

	listedID, ok := listed["id"].(string)
	if !ok || listedID == "" {
		stop()
		t.Fatalf("the listed session names no id: %v", listed)
	}

	waitUntilWithin(t, 3*time.Minute, "the listed dev session to run", func() bool {
		code, got := call(http.MethodGet, "/api/v1/browser/sessions/"+listedID, nil)

		if code != http.StatusOK || stateOf(got) == "released" || stateOf(got) == "failed" {
			stop()
			t.Fatalf("the listed dev session reads %d %v", code, got)
		}

		return stateOf(got) == "running"
	})

	if code, got := call(http.MethodPost, "/api/v1/browser/sessions/"+listedID+"/release", nil); code >= 300 {
		stop()
		t.Fatalf("release the listed dev session: %d %v", code, got)
	}

	waitUntilWithin(t, 3*time.Minute, "the listed dev session to be released", func() bool {
		_, got := call(http.MethodGet, "/api/v1/browser/sessions/"+listedID, nil)

		return stateOf(got) == "released"
	})

	// A KEY IS NEVER A PERSON'S, AND NOTHING ELSE SIGNS ANYONE IN.
	if code, _ := call(http.MethodGet, "/api/v1/workspaces", nil); code < 400 {
		t.Errorf("an application's key read a person's workspaces on the dev edge: %d", code)
	}

	stop()

	// A SECOND RUN KEEPS ITS APPLICATION AND GOLDEN, AND MINTS NO KEY UNASKED; the first key still serves.
	again, _, stopAgain := run(false, billet)

	if again.ApplicationID != ready.ApplicationID || again.Golden != ready.Golden || again.Key != "" {
		t.Errorf("a second run served %+v, want application %s and golden %s again with no new key", again,
			ready.ApplicationID, ready.Golden)
	}

	ready.Origin = again.Origin

	if code, got := call(http.MethodGet, "/api/v1/browser/sessions/"+id, nil); code != http.StatusOK {
		t.Errorf("the first key on a second run: %d %v", code, got)
	}

	stopAgain()

	// ANOTHER BILLET (as an upgrade brings) IS NEVER RUN IN THE OLD IMAGE: a golden is built from it,
	// and the one built from the old billet retired.
	upgraded := append(bytes.Clone(billet), 0)

	third, said, stopThird := run(false, upgraded)
	defer stopThird()

	if third.Golden == "" || third.Golden == ready.Golden {
		t.Errorf("a run with another billet served golden %q, want a new one built from it", third.Golden)
	}

	if !strings.Contains(said.String(), "Retired browser golden "+ready.Golden) {
		t.Errorf("a run with another billet did not retire golden %s:\n%s", ready.Golden, said.String())
	}
}

// stateOf is a session's state as the API answered it, empty where it said none.
func stateOf(got map[string]any) string {
	state, ok := got["state"].(string)
	if !ok {
		return ""
	}

	return state
}
