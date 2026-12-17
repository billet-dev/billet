package host

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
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
