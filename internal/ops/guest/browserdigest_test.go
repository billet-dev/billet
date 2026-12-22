package guest

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/guestbrowser"
)

// THE DIGEST COMMAND SAYS WHICH BY ITS STATUS (#2168): a refusal and a version it does not take each
// answer a status of its own, apart from the 1 a usage error and a billet before the digest answer,
// so a completion records a refusal apart from an image whose billet takes no digest.
func TestTheBrowserDigestCommandSaysARefusalApartByItsStatus(t *testing.T) {
	t.Parallel()

	if guestbrowser.DigestExitRefused == 1 || guestbrowser.DigestExitVersion == 1 ||
		guestbrowser.DigestExitRefused == guestbrowser.DigestExitVersion {
		t.Fatalf("the digest's statuses are %d and %d, which a billet before it, or each other, answers",
			guestbrowser.DigestExitRefused, guestbrowser.DigestExitVersion)
	}

	dir := t.TempDir()
	chrome := filepath.Join(dir, "chrome", "chrome")

	if err := os.MkdirAll(filepath.Dir(chrome), 0o755); err != nil {
		t.Fatal(err)
	}

	// Under syscall.ForkLock, or a child another test forked meanwhile holds it open for writing past its close,
	// which a digest refuses (#2484).
	syscall.ForkLock.Lock()
	err := os.WriteFile(chrome, []byte("a browser"), 0o644)
	syscall.ForkLock.Unlock()

	if err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		args []string
		code int
	}{
		"a version it does not take": {[]string{"--version", "2", "--chrome", chrome}, guestbrowser.DigestExitVersion},
		"no version":                 {[]string{"--chrome", chrome}, guestbrowser.DigestExitVersion},
		"a directory that is not there": {[]string{"--version", "1", "--chrome", filepath.Join(dir, "gone", "chrome")},
			guestbrowser.DigestExitRefused},
		"an argument it does not take": {[]string{"--version", "1", "--chrome", chrome, "more"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var out, errOut bytes.Buffer

			err := browser(t.Context(), cli.Env{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")},
				append([]string{"digest"}, c.args...))
			if got := cli.ExitStatus(err); err == nil || got != c.code {
				t.Errorf("%v, exit %d, want %d", err, got, c.code)
			}

			// NOTHING ON ITS STANDARD OUTPUT, which a completion reads as the digest.
			if out.Len() != 0 {
				t.Errorf("it printed %q, want nothing", out.String())
			}
		})
	}

	// A DIGEST TAKEN EXITS 0 AND PRINTS IT, where a guest takes one.
	if runtime.GOOS != "linux" {
		return
	}

	var out bytes.Buffer

	err = browser(t.Context(), cli.Env{Stdout: &out, Stderr: &out, Stdin: strings.NewReader("")},
		[]string{"digest", "--version", "1", "--chrome", chrome})
	if err != nil || !regexp.MustCompile(`^[0-9a-f]{64}\n$`).MatchString(out.String()) {
		t.Errorf("a digest taken: %v, printed %q, want one digest", err, out.String())
	}
}
