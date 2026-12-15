package guest

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
)

// THE DIGEST'S VERSION IS ASKED, NEVER ASSUMED (#1109): a caller records what it printed as the
// version it named, so one it does not take, or none named, is refused before anything is read;
// the version it takes is printed as one line of lower-case hex.
func TestTheDigestCommandTakesOnlyTheVersionItIsAsked(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "chrome")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "chrome"), []byte("ELF"), 0o755); err != nil {
		t.Fatal(err)
	}

	chrome := filepath.Join(dir, "chrome")

	for name, args := range map[string][]string{
		"no version":    {"--chrome", chrome},
		"version 2":     {"--version", "2", "--chrome", chrome},
		"an argument":   {"--version", "1", "--chrome", chrome, "extra"},
		"version 0 too": {"--version", "0", "--chrome", chrome},
	} {
		var out strings.Builder

		env := cli.Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: io.Discard, Getenv: func(string) string { return "" }}

		err := browser(t.Context(), env, append([]string{"digest"}, args...))
		if err == nil || out.String() != "" {
			t.Errorf("%s: printed %q and answered %v, want a refusal and nothing printed", name, out.String(), err)
		}

		if name != "an argument" && (err == nil || !strings.Contains(err.Error(), "is not one this billet takes")) {
			t.Errorf("%s: answered %v, want the version refused", name, err)
		}
	}

	if runtime.GOOS != "linux" {
		return
	}

	var out strings.Builder

	env := cli.Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: io.Discard, Getenv: func(string) string { return "" }}
	if err := browser(t.Context(), env, []string{"digest", "--version", "1", "--chrome", chrome}); err != nil {
		t.Fatalf("version 1 answered %v", err)
	}

	if line := strings.TrimSuffix(out.String(), "\n"); len(line) != 64 || strings.Trim(line, "0123456789abcdef") != "" {
		t.Fatalf("version 1 printed %q, want one line of 64 lower-case hex", out.String())
	}
}
