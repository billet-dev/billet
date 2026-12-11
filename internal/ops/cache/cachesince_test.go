package cache

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
)

// `billet cache status --since` TAKES DAYS AS WELL AS A DURATION (#1885), as every --since that is
// a span does: `7d` is read, and the missing configuration is what is refused; `soon` is refused
// by the flag's name.
func TestCacheStatusSinceTakesDays(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "no-such-billet.yaml")

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out, Stdin: strings.NewReader(""), Getenv: func(string) string { return "" }}

	err := cmdCacheStatus(t.Context(), env, []string{"--config", missing, "--since", "7d"})
	if err == nil || strings.Contains(err.Error()+out.String(), "invalid value") {
		t.Errorf("cache status --since 7d = %v (%q); want it read, and the missing configuration refused", err, out.String())
	}

	out.Reset()

	if err := cmdCacheStatus(t.Context(), env, []string{"--config", missing, "--since", "soon"}); err == nil ||
		!strings.Contains(err.Error()+out.String(), "since") {
		t.Errorf("cache status --since soon = %v (%q); want the flag refused by name", err, out.String())
	}
}
