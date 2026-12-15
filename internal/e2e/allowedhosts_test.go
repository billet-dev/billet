package e2e

import (
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	sessions "github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider/simulated"
	"github.com/billet-dev/billet/internal/webauth"
)

// AN APPLICATION'S ALLOWED HOSTS GO THROUGH THE ASSEMBLED EDGE AS THEY ARE MEANT TO (#1031): a
// session asking for a list is recorded with it, shown with it, and started on its node with its
// engine held to it (the list carried from the API through the ledger, the controller and the node
// wire to the guest); a list of nothing is the request's fault (400); a context made with a list
// keeps it and shows it; and a list the ledger holds that billet did not write is the control
// plane's could-not-tell when a session would run under it (503), and shown as unreadable on a
// session that has it, never as no list.
func TestAllowedHostsGoThroughTheEdge(t *testing.T) {
	host := simulated.NewHost()
	engines := newSessionEngines(t)
	host.ServeBrowsers(engines.serve)

	gh := newSignInGitHub(t, "acme/billet-test")
	certPath, keyPath, pool := edgeCertificate(t)

	secret := filepath.Join(t.TempDir(), "signin-secret")
	if err := os.WriteFile(secret, []byte("the-sign-in-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := ln.Addr().String()
	origin := "https://" + addr
	gh.registers(origin + "/auth/github/callback")

	gate := &gatedProvider{}
	contexts := filepath.Join(t.TempDir(), "contexts")

	s := newStack(t, browserStackOpts(host, gate, withEdgeGitHub(gh.srv.URL), withEdgeListener(ln),
		withConfigure(func(cfg *config.Config) {
			cfg.Server.Browsers = &config.BrowsersConfig{GoldenImages: []string{workspaceImage},
				MaxVCPU: workspaceVCPU, MaxMemory: workspaceMemory,
				Contexts: &config.BrowserContextsConfig{Store: config.BrowserContextStore{Directory: contexts}}}
			cfg.Server.Edge = &config.EdgeConfig{Listen: addr, PublicURL: origin,
				TLS:          &config.EdgeTLSConfig{CertFile: certPath, KeyFile: keyPath},
				GitHub:       &config.EdgeGitHubConfig{ClientID: "Iv23liE2E", ClientSecretFile: secret},
				Applications: &config.EdgeApplicationsConfig{}}
		}))...)
	stop := s.run(t)
	defer stop()

	buildBrowserGolden(t, s)
	app := anApplication(t, s)

	key := webauth.ApplicationKeyPrefix + strings.Repeat("H", 43)
	if _, err := s.alloc.CreateApplicationKey(t.Context(), alloc.NewApplicationKey{ApplicationID: app.ID,
		Hash: webauth.HashOf(key), Prefix: key[:12], Label: "e2e",
		Scopes: []string{webauth.ScopeBrowserContexts, webauth.ScopeBrowserSessions},
		By:     "operator e2e"}); err != nil {
		t.Fatalf("CreateApplicationKey: %v", err)
	}

	client := &http.Client{Timeout: 10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}

	call := func(method, path, body string) (int, []byte) {
		t.Helper()

		req, err := http.NewRequestWithContext(t.Context(), method, origin+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}

		req.Header.Set("Authorization", "Bearer "+key)

		resp, err := client.Do(req)
		if err != nil {
			return 0, nil
		}
		defer resp.Body.Close()

		out, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}

		return resp.StatusCode, out
	}

	deadline := time.Now().Add(30 * time.Second)
	for code, _ := call(http.MethodGet, "/healthz", ""); code != http.StatusOK; code, _ = call(http.MethodGet,
		"/healthz", "") {
		if time.Now().After(deadline) {
			t.Fatal("the controller never served its edge")
		}

		time.Sleep(50 * time.Millisecond)
	}

	sessionsOf := func() int {
		t.Helper()

		got, err := s.alloc.BrowserSessionsOf(t.Context(), app.ID, true, 10)
		if err != nil {
			t.Fatal(err)
		}

		return len(got)
	}

	// A LIST A HOST ENFORCES IS RECORDED, SHOWN, AND CARRIED TO THE SESSION'S ENGINE.
	code, body := call(http.MethodPost, "/api/v1/browser/sessions",
		`{"allowed_hosts": ["WWW.amazon.com", "amazon.com"]}`)

	var listed api.BrowserSessionResponse
	if code != http.StatusCreated || json.Unmarshal(body, &listed) != nil ||
		!slices.Equal(listed.AllowedHosts, []string{"amazon.com", "www.amazon.com"}) {
		t.Fatalf("a session asking for a list answered %d %s, want 201 with its list", code, body)
	}

	awaitSession(t, s, listed.ID, sessions.StateRunning)

	engine := engines.of(listed.ID)
	if engine == nil {
		t.Fatal("the listed session's engine was never asked")
	}

	engine.mu.Lock()
	held := slices.Clone(engine.hosts)
	engine.mu.Unlock()

	if len(held) != 1 || !slices.Equal(held[0], []string{"amazon.com", "www.amazon.com"}) {
		t.Fatalf("the listed session's engine was started held to %q, want its list", held)
	}

	// A LIST OF NOTHING IS THE REQUEST'S FAULT, never read as no list.
	if code, body := call(http.MethodPost, "/api/v1/browser/sessions", `{"allowed_hosts": []}`); code !=
		http.StatusBadRequest {
		t.Fatalf("a session asking for a list of nothing answered %d %s, want 400", code, body)
	}

	// A CONTEXT MADE WITH A LIST KEEPS IT, and shows it.
	code, body = call(http.MethodPost, "/api/v1/browser/contexts",
		`{"external_id": "user-1", "allowed_hosts": ["WWW.amazon.com", "m.media-amazon.com"]}`)

	var made api.BrowserContextResponse
	if code != http.StatusCreated || json.Unmarshal(body, &made) != nil {
		t.Fatalf("a context with a list answered %d %s", code, body)
	}

	want := []string{"m.media-amazon.com", "www.amazon.com"}

	code, body = call(http.MethodGet, "/api/v1/browser/contexts/"+made.ID, "")

	var read api.BrowserContextResponse
	if code != http.StatusOK || json.Unmarshal(body, &read) != nil || !slices.Equal(read.AllowedHosts, want) ||
		read.AllowedHostsUnreadable {
		t.Fatalf("the context reads %d %s, want its list %q", code, body, want)
	}

	// A SESSION WITH NO LIST STARTS AS EVER; then a list billet did not write, on its application
	// and on the session itself.
	code, body = call(http.MethodPost, "/api/v1/browser/sessions", `{}`)

	var started api.BrowserSessionResponse
	if code != http.StatusCreated || json.Unmarshal(body, &started) != nil || started.AllowedHosts != nil {
		t.Fatalf("a session with no list answered %d %s", code, body)
	}

	if err := s.db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE applications SET allowed_hosts = $1 WHERE application_id = $2`,
			"b.example a.example", app.ID); err != nil {
			return err
		}

		_, err := tx.ExecContext(t.Context(), `UPDATE browser_sessions SET allowed_hosts = $1 WHERE id = $2`,
			"*.example", started.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	before := sessionsOf()

	if code, body := call(http.MethodPost, "/api/v1/browser/sessions", `{}`); code != http.StatusServiceUnavailable ||
		!strings.Contains(string(body), string(api.CodeAllowedHostsUnreadable)) {
		t.Fatalf("a session under an unreadable list answered %d %s, want 503 %s", code, body,
			api.CodeAllowedHostsUnreadable)
	}

	if n := sessionsOf(); n != before {
		t.Fatalf("a session refused under an unreadable list was recorded: %d sessions, want %d", n, before)
	}

	code, body = call(http.MethodGet, "/api/v1/browser/sessions/"+started.ID, "")

	var unreadable api.BrowserSessionResponse
	if code != http.StatusOK || json.Unmarshal(body, &unreadable) != nil || !unreadable.AllowedHostsUnreadable ||
		unreadable.AllowedHosts != nil {
		t.Fatalf("a session with an unreadable list reads %d %s, want it shown unreadable", code, body)
	}
}
