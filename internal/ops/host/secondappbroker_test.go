package host

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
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
