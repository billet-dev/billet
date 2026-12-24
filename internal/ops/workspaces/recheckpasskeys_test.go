package workspaces

import (
	"bytes"
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
)

// THE COMMAND REACHES THE LEDGER (#2452): a golden no ledger holds is said not to be found, never reported
// as one that will be asked again.
func TestRecheckPasskeysOfNoGoldenIsRefused(t *testing.T) {
	t.Parallel()

	cfgPath, _ := goldenHost(t)

	var out bytes.Buffer

	err := goldens(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, []string{"recheck-passkeys", "--config", cfgPath,
		"0123456789abcdef0123456789abcdef"})
	if !errors.Is(err, alloc.ErrGoldenNotFound) || out.Len() != 0 {
		t.Errorf("it answered %v and printed %q, want the golden not found", err, out.String())
	}
}
