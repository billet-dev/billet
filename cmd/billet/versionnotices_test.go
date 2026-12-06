package main

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/notices"
	"github.com/junioryono/billet/internal/version"
)

// THE BINARY CARRIES ITS NOTICES, which is how a copy of billet that left the
// archive it came in still satisfies the licenses of what it links.
func TestVersionNoticesPrintsTheEmbeddedNotices(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	env := cli.Env{Stdout: &out, Stderr: io.Discard, Getenv: func(string) string { return "" }}

	if err := cmdVersion(t.Context(), env, []string{"--notices"}); err != nil {
		t.Fatal(err)
	}

	got := out.String()
	if got != notices.Text() {
		t.Fatalf("billet version --notices printed %d bytes, want the %d of the embedded notices",
			len(got), len(notices.Text()))
	}
	for _, want := range []string{"Third-party notices for billet", "The Go standard library", "github.com/jackc/pgx/v5"} {
		if !strings.Contains(got, want) {
			t.Errorf("the notices do not name %q", want)
		}
	}
}

// --release PRINTS THE RELEASE ALONE, the one line a pool host's prelude compares with the
// release its control plane exports (#1558).
func TestVersionReleasePrintsTheReleaseAlone(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	env := cli.Env{Stdout: &out, Stderr: io.Discard, Getenv: func(string) string { return "" }}

	if err := cmdVersion(t.Context(), env, []string{"--release"}); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != version.Build()+"\n" {
		t.Fatalf("billet version --release printed %q, want %q alone", got, version.Build())
	}
}

// --release AND --notices TOGETHER ARE REFUSED: each prints instead of the version, and
// one would be dropped without a word.
func TestVersionReleaseAndNoticesAreRefusedTogether(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	env := cli.Env{Stdout: &out, Stderr: io.Discard, Getenv: func(string) string { return "" }}

	err := cmdVersion(t.Context(), env, []string{"--release", "--notices"})
	if err == nil || !strings.Contains(err.Error(), "give one") || out.Len() != 0 {
		t.Fatalf("both flags answered %v and printed %q", err, out.String())
	}
}

func TestVersionWithoutNoticesPrintsNoNotices(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	env := cli.Env{Stdout: &out, Stderr: io.Discard, Getenv: func(string) string { return "" }}

	if err := cmdVersion(t.Context(), env, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "Third-party notices") || !strings.HasPrefix(out.String(), "billet ") {
		t.Fatalf("plain billet version printed %q", out.String())
	}
}
