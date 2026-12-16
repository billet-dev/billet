package e2e

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/application"
	sessions "github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider/simulated"
	"github.com/billet-dev/billet/internal/webauth"
)

// A DEPLOYMENT WITH NO GITHUB SERVES A SESSION THROUGH ITS EDGE (ADR-065, #2199): no github section,
// no target and no job, an application its operator named the owner of, and an edge that signs
// nobody in and serves that application's key alone; its session started, run and released through
// the edge, and a person's sign-in answered that there is nothing to sign in with.
func TestADeploymentWithNoGitHubServesASessionThroughItsEdge(t *testing.T) {
	host := simulated.NewHost()
	engines := newSessionEngines(t)
	host.ServeBrowsers(engines.serve)

	certPath, keyPath, pool := edgeCertificate(t)

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := ln.Addr().String()
	origin := "https://" + addr
	noJobs := false

	s := newStack(t, browserStackOpts(host, &gatedProvider{}, withTiers([]config.Tier{}), withEdgeListener(ln),
		withAlsoConfigure(func(cfg *config.Config) {
			cfg.GitHub, cfg.Targets, cfg.Server.Jobs = nil, nil, &noJobs
			cfg.Server.Edge = &config.EdgeConfig{Listen: addr, PublicURL: origin,
				TLS:          &config.EdgeTLSConfig{CertFile: certPath, KeyFile: keyPath},
				Applications: &config.EdgeApplicationsConfig{}}
		}))...)
	stop := s.run(t)
	defer stop()

	if len(s.tiers) != 0 {
		t.Fatalf("the plane holds %d tiers, want none", len(s.tiers))
	}

	buildBrowserGolden(t, s)

	app, err := s.alloc.CreateOperatorApplication(t.Context(), "platform-app", "platform",
		application.Quotas{Contexts: 1, ConcurrentSessions: 2, SessionsPerMinute: 10},
		application.Quotas{Contexts: 10, ConcurrentSessions: 10, SessionsPerMinute: 60}, "operator e2e")
	if err != nil {
		t.Fatalf("CreateOperatorApplication: %v", err)
	}

	key := webauth.ApplicationKeyPrefix + strings.Repeat("N", 43)
	if _, err := s.alloc.CreateApplicationKey(t.Context(), alloc.NewApplicationKey{ApplicationID: app.ID,
		Hash: webauth.HashOf(key), Prefix: key[:12], Label: "e2e", Scopes: []string{webauth.ScopeBrowserSessions},
		By: "operator e2e"}); err != nil {
		t.Fatalf("CreateApplicationKey: %v", err)
	}

	client := &http.Client{Timeout: 10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}

	call := func(method, path, bearer, body string) (int, []byte) {
		t.Helper()

		req, err := http.NewRequestWithContext(t.Context(), method, origin+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}

		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}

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
	for code, _ := call(http.MethodGet, "/healthz", "", ""); code != http.StatusOK; code, _ = call(http.MethodGet,
		"/healthz", "", "") {
		if time.Now().After(deadline) {
			t.Fatal("the control plane never served its edge")
		}

		time.Sleep(50 * time.Millisecond)
	}

	// NOBODY SIGNS IN HERE: the edge's root says to a browser there is nothing to sign in with, and
	// the API answers a person's request, with no key, as unauthenticated.
	page, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin+"/", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	page.Header.Set("Accept", "text/html")

	resp, err := client.Do(page)
	if err != nil {
		t.Fatalf("the edge's root: %v", err)
	}

	home, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if err != nil || resp.StatusCode != http.StatusNotFound || !strings.Contains(string(home), "Nothing to sign in with") {
		t.Errorf("the edge's root answered a browser %d %s (%v), want 404 with nothing to sign in with",
			resp.StatusCode, home, err)
	}

	if code, body := call(http.MethodGet, "/api/v1/workspaces", "", ""); code != http.StatusUnauthorized {
		t.Errorf("a person's request answered %d %s, want 401", code, body)
	}

	// THE OPERATOR'S APPLICATION STARTS A SESSION THROUGH THE EDGE, which runs and is released.
	code, body := call(http.MethodPost, "/api/v1/browser/sessions", key, `{}`)

	var started api.BrowserSessionResponse
	if code != http.StatusCreated || json.Unmarshal(body, &started) != nil || started.ID == "" {
		t.Fatalf("the application's session answered %d %s, want 201", code, body)
	}

	awaitSession(t, s, started.ID, sessions.StateRunning)

	if code, body := call(http.MethodPost, "/api/v1/browser/sessions/"+started.ID+"/release", key, `{}`); code >= 300 {
		t.Fatalf("its release answered %d %s", code, body)
	}

	awaitSession(t, s, started.ID, sessions.StateReleased)
}
