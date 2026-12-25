package app

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider/docker"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/webauth"
)

// freeDevListen is a loopback address with a port no listener holds now.
func freeDevListen(t *testing.T) string {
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

// THE DEV PLANE'S SHAPES ARE THE ONES ITS ASSEMBLY SERVES (#1031), no docker needed: its edge, built by
// ServeEdge, signs no person in and takes the application's key; its scheduler, with no tier, waits
// for its stop rather than refusing; and its application's key is minted where none stands, kept
// where one does, and replaced only when asked.
func TestTheDevPlaneServesItsShapes(t *testing.T) {
	dir := t.TempDir()
	dirs := devDirs(dir)

	ledgertest.Seed(t, dirs.server)

	listen := freeDevListen(t)
	o := DevBrowsersOptions{Dir: dir, Listen: listen, Owner: "developer"}
	cfg := devConfig(o, dirs, docker.DaemonFacts{CPUs: 4, Memory: 8 * config.GiB, Arch: config.ArchX64})

	cp, err := OpenControlPlane(t.Context(), cfg, devTestHost(), nil, ControlPlaneOptions{dev: true})
	if err != nil {
		t.Fatalf("the dev plane's open: %v", err)
	}

	t.Cleanup(func() { _ = cp.Close() })

	ctx, stop := context.WithCancel(t.Context())
	defer stop()

	ctl, err := cp.BecomeController(ctx, stop)
	if err != nil {
		t.Fatal(err)
	}
	defer ctl.Close()

	adopted, err := ctl.AdoptAuthority(ctx)
	if err != nil {
		t.Fatal(err)
	}

	fleet, err := ctl.ForgetFleet(ctx)
	if err != nil {
		t.Fatal(err)
	}

	wire, err := ctl.ServeWire(ctx, fleet, adopted)
	if err != nil {
		t.Fatal(err)
	}
	defer wire.Stop()

	published, err := ctl.PublishAuthority(ctx, wire)
	if err != nil {
		t.Fatal(err)
	}

	edge, err := ctl.ServeEdge(ctx, wire)
	if err != nil || edge.Addr() == nil {
		t.Fatalf("the dev edge was not served: %v", err)
	}

	scheduler, err := ctl.Schedule(wire, published, ScheduleOptions{})
	if err != nil {
		t.Fatal(err)
	}

	runCtx, endRun := context.WithCancel(ctx)
	ran := make(chan error, 1)

	go func() { ran <- scheduler.Run(runCtx) }()

	// A PLANE WITHOUT JOBS WAITS: it has not returned while the edge is asked.
	origin := "http://" + edge.Addr().String()

	// A TRANSPORT OF THE TEST'S OWN, never net/http's shared one another test's server can drop.
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)

	client := &http.Client{Transport: transport, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path, key string) int {
		t.Helper()

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin+path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}

		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}

		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		_ = resp.Body.Close()

		return resp.StatusCode
	}

	// NO PERSON SIGNS IN: GitHub's sign-in is no route of this edge.
	if code := get("/auth/github/start", ""); code < 400 {
		t.Errorf("the dev edge began a person's sign-in: %d", code)
	}

	a := ctl.Allocator()

	app, key, err := devApplication(t.Context(), a, o)
	if err != nil || key == "" {
		t.Fatalf("a new dev application: key %q, %v", key, err)
	}

	if app.Owner.Type != alloc.LocalOwnerType || app.Owner.Login != "developer" {
		t.Errorf("the dev application is owned by %+v", app.Owner)
	}

	if code := get("/api/v1/application", key.Reveal()); code != http.StatusOK {
		t.Errorf("the dev edge answered its application's key with %d", code)
	}

	if code := get("/api/v1/application", ""); code != http.StatusUnauthorized {
		t.Errorf("the dev edge answered no credential with %d", code)
	}

	// A KEY STANDS: none is minted unasked, and the one there still serves.
	if _, again, err := devApplication(t.Context(), a, o); err != nil || again != "" {
		t.Errorf("a dev application with a key: minted %q, %v", again, err)
	}

	if code := get("/api/v1/application", key.Reveal()); code != http.StatusOK {
		t.Errorf("the standing key after a start that minted none answered %d", code)
	}

	// ASKED, A NEW ONE, AND THE OLD ONE REVOKED.
	renew := o
	renew.NewKey = true

	_, fresh, err := devApplication(t.Context(), a, renew)
	if err != nil || fresh == "" || fresh == key {
		t.Fatalf("a new key asked for: %q, %v", fresh, err)
	}

	if code := get("/api/v1/application", fresh.Reveal()); code != http.StatusOK {
		t.Errorf("the new key answered %d", code)
	}

	waitRevoked(t, get, key)

	// EVERY KEY REVOKED, THE NEXT START MINTS ONE.
	keys, err := a.ApplicationKeys(t.Context(), app.ID, 100)
	if err != nil {
		t.Fatal(err)
	}

	for i := range keys {
		if _, err := a.RevokeApplicationKey(t.Context(), keys[i].ID, alloc.ApplicationKeyRevoked, "test"); err != nil {
			t.Fatal(err)
		}
	}

	if _, minted, err := devApplication(t.Context(), a, o); err != nil || minted == "" {
		t.Errorf("a dev application with every key revoked: minted %q, %v", minted, err)
	}

	select {
	case err := <-ran:
		t.Fatalf("the dev scheduler returned %v before its stop", err)
	default:
	}

	endRun()

	select {
	case err := <-ran:
		if err != nil {
			t.Errorf("the dev scheduler stopped with %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the dev scheduler did not stop")
	}
}

// waitRevoked waits for the edge to refuse key, which its watch ends once revoked.
func waitRevoked(t *testing.T, get func(path, key string) int, key webauth.Secret) {
	t.Helper()

	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		code := get("/api/v1/application", key.Reveal())

		switch {
		case code == http.StatusUnauthorized:
			return
		case code != http.StatusOK:
			t.Fatalf("a revoked key answered %d, want 401", code)
		case time.Now().After(deadline):
			t.Fatal("a revoked key still served")
		}
	}
}

// A DIRECTORY IS DEV'S ONLY ONCE IT SAYS SO, AND NOTHING IS MADE IN ONE THAT IS NOT (#1031): ServeDevBrowsers
// on a deployment's state directory, or a directory holding anything else, refuses before it makes
// anything there or asks any daemon; a fresh one is marked, and a marked one is dev's again.
func TestADirectoryIsDevsOnlyOnceItSaysSo(t *testing.T) {
	t.Parallel()

	for name, held := range map[string]string{"a deployment's state": "server/billet.db", "a home": ".bashrc"} {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(held)), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(dir, held), nil, 0o600); err != nil {
			t.Fatal(err)
		}

		err := ServeDevBrowsers(t.Context(), DevBrowsersOptions{Dir: dir, Listen: "127.0.0.1:8411", Owner: "developer",
			Billet: func() ([]byte, error) { return nil, nil }, Docker: filepath.Join(dir, "no-docker")})
		if err == nil || !strings.Contains(err.Error(), "did not make") {
			t.Errorf("%s: %v, want refused as not dev's", name, err)
		}

		for _, made := range []string{devMarker, "node", "contexts", "backend"} {
			if _, err := os.Lstat(filepath.Join(dir, made)); err == nil {
				t.Errorf("%s: a refused directory gained %s", name, made)
			}
		}
	}

	fresh := t.TempDir()

	if err := claimDevDir(fresh); err != nil {
		t.Fatalf("a fresh directory: %v", err)
	}

	if err := os.MkdirAll(filepath.Join(fresh, "server"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(fresh, "server", "billet.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := claimDevDir(fresh); err != nil {
		t.Errorf("a directory dev marked, holding its ledger: %v", err)
	}
}

// THE EDGE LISTENS ON LOOPBACK BY ITS IP AND A PORT, which its origin names to every viewer.
func TestADevEdgeListensOnLoopbackByItsIP(t *testing.T) {
	t.Parallel()

	for addr, want := range map[string]bool{
		"127.0.0.1:8411": true, "[::1]:8411": true,
		"localhost:8411": false, "127.0.0.1:0": false, "127.0.0.1:00": false, "127.0.0.1:abc": false,
		"[::1%lo0]:8411": false, "0.0.0.0:8411": false, "192.168.1.2:8411": false, "8411": false,
	} {
		if got := devListen(addr); got != want {
			t.Errorf("devListen(%q) = %v, want %v", addr, got, want)
		}
	}
}
