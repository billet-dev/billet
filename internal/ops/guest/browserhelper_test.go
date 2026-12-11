package guest

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
)

// THE HELPER COMMAND DOES ITS OPERATION AND SAYS A PACK'S REFUSAL BY ITS STATUS: `billet guest
// browser helper DIR make NAME` makes the launch's tree, a restore of what is no pack and a pack
// of a profile it may not carry each exit 3, and a call that is not one is refused.
func TestTheBrowserHelperCommandDoesItsOperationAndSaysARefusalByItsStatus(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out, Stdin: strings.NewReader("")}

	if err := browser(t.Context(), env, []string{"helper", dir, "make", "launch-1"}); err != nil {
		t.Fatal(err)
	}

	if info, err := os.Lstat(filepath.Join(dir, "launch-1", "profile")); err != nil || !info.IsDir() {
		t.Errorf("the launch's profile: %v, %v", info, err)
	}

	env.Stdin = strings.NewReader("not a pack")

	err := browser(t.Context(), env, []string{"helper", dir, "restore", "launch-1"})
	if got := cli.ExitStatus(err); got != 3 {
		t.Errorf("a restore of what is no pack: %v, exit %d, want 3", err, got)
	}

	// A PROFILE THE PACK REFUSES, a file linked twice, exits 3 too.
	preferences := filepath.Join(dir, "launch-1", "profile", "Default", "Preferences")
	if err := os.MkdirAll(filepath.Dir(preferences), 0o700); err != nil || os.WriteFile(preferences, []byte("x"), 0o600) != nil ||
		os.Link(preferences, filepath.Join(filepath.Dir(preferences), "Cookies")) != nil {
		t.Fatal(err)
	}

	err = browser(t.Context(), env, []string{"helper", dir, "pack", "launch-1"})
	if got := cli.ExitStatus(err); got != 3 {
		t.Errorf("a pack of a profile with a file linked twice: %v, exit %d, want 3", err, got)
	}

	if err := browser(t.Context(), env, []string{"helper", dir, "make"}); err == nil {
		t.Error("a helper call missing its name was run")
	}
}
