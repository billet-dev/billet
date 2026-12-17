package host

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/tokenbroker"
)

// A SECOND APP UNDER A BROKER IS CHECKED THROUGH IT (ADR-025's amendment, #2149): maintenance asks it
// nothing, and a client key that is not there fails the check as the broker client's failure, never
// as a key the host should hold.
func TestASecondAppUnderABrokerIsCheckedThroughIt(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Server: &config.ServerConfig{TokenBroker: &config.TokenBrokerConfig{
		URL: "https://broker.internal:8443", ClientKeyPath: filepath.Join(t.TempDir(), "absent.key")}}}
	target := config.GitHubTarget{Name: config.DefaultTargetName, Org: "acme"}

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out, Getenv: os.Getenv}

	if err := checkSecondAppThroughBroker(t.Context(), env, cfg, target, "workspaces", 997, 998, true); err != nil ||
		!strings.Contains(out.String(), "its key held by the token broker") ||
		!strings.Contains(out.String(), "verification skipped during maintenance") {
		t.Errorf("maintenance answered %v:\n%s", err, out.String())
	}

	out.Reset()

	err := checkSecondAppThroughBroker(t.Context(), env, cfg, target, "comments", 999, 1000, false)
	if err == nil || !strings.Contains(err.Error(), "the token broker's client") ||
		!strings.Contains(out.String(), "comments  FAILED") {
		t.Errorf("a client key that is not there answered %v:\n%s", err, out.String())
	}
}

// THE WHOLE CHECK REACHES A TARGET'S SECOND APPS UNDER A BROKER (#2149), after the runner App's broker
// verdict, which once ended the target's checks before them: in maintenance it asks nothing, and says
// so for each.
func TestTheCheckReachesTheSecondAppsUnderABroker(t *testing.T) {
	t.Setenv("BILLET_MAINTENANCE", "1")

	cfgPath := checkConfigFixture(t)

	body, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	clientKey := filepath.Join(t.TempDir(), "client.key")
	if _, err := tokenbroker.CreateClientKey(clientKey); err != nil {
		t.Fatalf("CreateClientKey: %v", err)
	}

	brokered := regexp.MustCompile(`(?m)^ {2}private_key_path: .*\n`).ReplaceAllString(string(body), "")
	brokered = strings.Replace(brokered, "  max_memory: 32GiB\n", "  max_memory: 32GiB\n  token_broker:\n"+
		"    url: https://broker.internal:8443\n    client_key_path: "+clientKey+"\n", 1)
	brokered = strings.Replace(brokered, "tiers:\n", "  workspaces_app:\n    app_id: 997\n    installation_id: 998\n"+
		"  comments_app:\n    app_id: 999\n    installation_id: 1000\ntiers:\n", 1)

	if err := os.WriteFile(cfgPath, []byte(brokered), 0o600); err != nil {
		t.Fatal(err)
	}

	out := capture(t, func() {
		_, err = runCheck(t.Context(), processEnv(), checkOptions{configPath: cfgPath})
	})
	if err != nil {
		t.Fatalf("the check failed: %v\n%s", err, out)
	}

	for _, want := range []string{"workspaces app 997, installation 998, its key held by the token broker",
		"comments app 999, installation 1000, its key held by the token broker",
		"workspaces  (verification skipped during maintenance)", "comments  (verification skipped during maintenance)"} {
		if !strings.Contains(out, want) {
			t.Errorf("the check does not say %q:\n%s", want, out)
		}
	}
}

// A SECOND APP IS VERIFIED THROUGH A BROKER ONLY AS THE KIND ITS REGISTRATION NAMES (#2149): the
// installation-token route mints the same read token for every kind, so a workspaces App the broker
// registered as a comments App fails the check rather than passing it and failing every repository
// token; a broker too old to say is could-not-tell, and a read token wider than metadata: read too.
func TestASecondAppIsVerifiedAsTheKindTheBrokerRegistered(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		kind  string
		grant map[string]string
		says  string
		fails bool
	}{
		"its own kind":     {kind: "workspaces", says: "workspaces  verified through the token broker"},
		"another kind":     {kind: "comments", says: "workspaces  FAILED", fails: true},
		"a broker too old": {says: "workspaces  UNVERIFIED: the token broker minted the read token"},
		"a runner registration": {kind: "runner", grant: map[string]string{"metadata": "read",
			"organization_self_hosted_runners": "write"}, says: "workspaces  FAILED", fails: true},
		"a wider read grant": {kind: "workspaces", grant: map[string]string{"metadata": "read", "contents": "write"}, says: "workspaces  UNVERIFIED"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			deployment, err := state.DeploymentID(dir)
			if err != nil {
				t.Fatalf("DeploymentID: %v", err)
			}

			clientKey := filepath.Join(t.TempDir(), "client.key")
			if _, err := tokenbroker.CreateClientKey(clientKey); err != nil {
				t.Fatalf("CreateClientKey: %v", err)
			}

			grant := tc.grant
			if grant == nil {
				grant = map[string]string{"metadata": "read"}
			}

			var asked atomic.Int32

			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)

				var req struct {
					AppID          int64 `json:"app_id"`
					InstallationID int64 `json:"installation_id"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.AppID != 997 ||
					req.InstallationID != 998 {
					t.Errorf("the broker was asked %+v (%v), want app 997's installation 998", req, err)
				}

				answer := map[string]any{
					"deployment": deployment, "token": "a-token",
					"expires_at":  time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
					"permissions": grant,
				}

				// AN OLDER BROKER WRITES NO KIND AT ALL, rather than an empty one.
				if tc.kind != "" {
					answer["kind"] = tc.kind
				}

				if err := json.NewEncoder(w).Encode(answer); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
				}
			}))
			srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS13}
			srv.StartTLS()
			t.Cleanup(srv.Close)

			roots := filepath.Join(t.TempDir(), "roots.pem")
			if err := os.WriteFile(roots, pem.EncodeToMemory(&pem.Block{
				Type: "CERTIFICATE", Bytes: srv.Certificate().Raw,
			}), 0o600); err != nil {
				t.Fatalf("write the roots: %v", err)
			}

			cfg := &config.Config{Server: &config.ServerConfig{
				IdentityDir: dir,
				TokenBroker: &config.TokenBrokerConfig{URL: srv.URL, CAFile: roots, ClientKeyPath: clientKey},
			}}

			var out bytes.Buffer

			err = checkSecondAppThroughBroker(t.Context(), cli.Env{Stdout: &out, Stderr: &out, Getenv: os.Getenv}, cfg,
				config.GitHubTarget{Name: config.DefaultTargetName, Org: "acme"}, "workspaces", 997, 998, false)

			if (err != nil) != tc.fails {
				t.Errorf("the check answered %v, want a failure: %v\n%s", err, tc.fails, out.String())
			}

			if !strings.Contains(out.String(), tc.says) {
				t.Errorf("printed:\n%s\nwant it to say %q", out.String(), tc.says)
			}

			if n := asked.Load(); n != 1 {
				t.Errorf("the broker was asked %d times, want once", n)
			}
		})
	}
}
