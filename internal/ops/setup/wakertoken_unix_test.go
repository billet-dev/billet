//go:build unix

package setup

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
)

const wakerTokenChild = "BILLET_TEST_WAKER_TOKEN_OUT"

// A CLOSED STDOUT ENDS IN THE COMMAND'S OWN WORDS, naming the file the token is in, never in a SIGPIPE. In
// a child process, where the stream is a real descriptor.
func TestAWakerTokenSurvivesAClosedStdout(t *testing.T) {
	if out := os.Getenv(wakerTokenChild); out != "" {
		if err := Init(t.Context(), cli.Env{Stdout: os.Stdout, Stderr: os.Stderr}, []string{"waker-token", "--out", out}); err != nil {
			_, _ = os.Stderr.WriteString(err.Error())
			os.Exit(3)
		}

		os.Exit(0)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	defer w.Close()

	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "token")

	var errs bytes.Buffer

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAWakerTokenSurvivesAClosedStdout$")
	cmd.Env = append(os.Environ(), wakerTokenChild+"="+path)
	cmd.Stdout, cmd.Stderr = w, &errs

	var exit *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 3 || !strings.Contains(errs.String(), path) {
		t.Errorf("the command ended %v saying %q, want its own error naming %s", err, errs.String(), path)
	}

	if _, err := os.Stat(path); err != nil {
		t.Errorf("the token is not where the command said: %v", err)
	}
}

// THE TOKEN IS WHERE THE PATH GIVEN LEADS, a link and what follows it included.
func TestAWakerTokenIsWhereItsPathLeads(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "elsewhere", "deep"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join(root, "elsewhere", "deep"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}

	path := root + "/link/../token"
	if err := Init(t.Context(), cli.Env{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}},
		[]string{"waker-token", "--out", path}); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(path); err != nil {
		t.Errorf("the path given does not lead to the token: %v", err)
	}

	// A PATH ITS CALLER COULD NOT OPEN is refused before a token is made: "..", past a directory that
	// cannot be searched, or is not there.
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o000); err != nil {
		t.Fatal(err)
	}

	for _, through := range []string{"locked", "missing"} {
		if through == "locked" && os.Geteuid() == 0 {
			continue
		}

		if err := Init(t.Context(), cli.Env{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}},
			[]string{"waker-token", "--out", root + "/" + through + "/../lost"}); err == nil {
			t.Errorf("a token was written through %s/..", through)
		}

		if _, err := os.Stat(filepath.Join(root, "lost")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a token was left where %s/.. leads: %v", through, err)
		}
	}

	t.Chdir(root)

	if err := Init(t.Context(), cli.Env{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}},
		[]string{"waker-token", "--out", "bare"}); err != nil {
		t.Errorf("a bare name: %v", err)
	}
}
