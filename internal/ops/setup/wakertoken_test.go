package setup

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
)

// A WAKER TOKEN IS WRITTEN TO ITS FILE AND PRINTED NOWHERE: only its SHA-256 is, on standard output.
func TestAWakerTokenIsWrittenAndNeverPrinted(t *testing.T) {
	seen := map[string]bool{}

	for range 2 {
		path := filepath.Join(t.TempDir(), "token")

		var out, errs bytes.Buffer
		if err := Init(t.Context(), cli.Env{Stdout: &out, Stderr: &errs}, []string{"waker-token", "--out", path}); err != nil {
			t.Fatalf("Init: %v", err)
		}

		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}

		// THE SHAPE THE WAKER TAKES, 32 random bytes and nothing after them, so a secret store given the
		// file whole holds the token whose hash was printed.
		token := string(body)
		if !regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`).MatchString(token) || seen[token] {
			t.Errorf("the file holds %d characters that are not one new token", len(token))
		}

		seen[token] = true

		digest := sha256.Sum256(body)
		if want := hex.EncodeToString(digest[:]) + "\n"; out.String() != want {
			t.Errorf("standard output is %q, want the token's SHA-256 alone, %q", out.String(), want)
		}

		if strings.Contains(out.String()+errs.String(), token) {
			t.Error("the token was printed")
		}

		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != fs.FileMode(0o600) {
			t.Errorf("the token's file is %v, %v; want 0600", info.Mode(), err)
		}

		// A TOKEN ALREADY THERE IS NEVER WRITTEN OVER.
		if err := Init(t.Context(), cli.Env{Stdout: &out, Stderr: &errs}, []string{"waker-token", "--out", path}); err == nil {
			t.Error("a second token was written over the first")
		}

		if again, err := os.ReadFile(path); err != nil || string(again) != token {
			t.Errorf("the first token was changed: %v", err)
		}
	}

	var out bytes.Buffer
	if err := Init(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, []string{"waker-token"}); err == nil ||
		!strings.Contains(err.Error(), "--out") {
		t.Errorf("without --out it answered %v", err)
	}
}

type noOutput struct{}

func (noOutput) Write([]byte) (int, error) { return 0, errors.New("no reader") }

// A DIGEST NOBODY WAS GIVEN IS AN ERROR that says where the token is, never a success.
func TestAWakerTokenWhoseHashCouldNotBePrintedIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")

	err := Init(t.Context(), cli.Env{Stdout: noOutput{}, Stderr: io.Discard}, []string{"waker-token", "--out", path})
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("Init = %v, want an error naming %s", err, path)
	}

	if body, readErr := os.ReadFile(path); readErr != nil || strings.Contains(err.Error(), string(body)) {
		t.Errorf("the token was lost or printed: %v", readErr)
	}
}
