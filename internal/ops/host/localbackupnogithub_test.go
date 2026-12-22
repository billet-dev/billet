package host

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/deployarchive"
)

// A RESTORE'S TARGET SAYS A CONTROL PLANE'S CONFIG WITH NO GITHUB SERVES NONE (ADR-065), which the
// plan holds an archive to, and names no App, no key and no broker; and an archive's App is printed
// as none, never as a zero identity.
func TestARestoreTargetWithNoGitHubSaysSo(t *testing.T) {
	var target deployarchive.Target

	noJobs := false

	archiveTargets(&config.Config{Server: &config.ServerConfig{Jobs: &noJobs, TokenBroker: &config.TokenBrokerConfig{}}},
		&target)

	if !target.NoGitHub || target.KeysWithBroker || !target.GitHub.IsZero() || target.AppKeyPath != "" ||
		len(target.Targets) != 0 {
		t.Errorf("a config with no GitHub planned %+v; want no GitHub and nothing of it", target)
	}

	if got := appWords(deployarchive.Manifest{NoGitHub: true}); !strings.Contains(got, "no GitHub") ||
		strings.Contains(got, "app 0") {
		t.Errorf("an archive with no GitHub prints its App as %q", got)
	}
}
