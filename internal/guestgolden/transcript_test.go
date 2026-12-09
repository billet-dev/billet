package guestgolden

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/guesthold"
)

// A TRANSCRIPT KEEPS ITS LAST MaxTranscript BYTES, and says where earlier ones were let go: what
// a build said last is where it failed.
func TestATranscriptKeepsItsLastBytes(t *testing.T) {
	t.Parallel()

	var tr Transcript

	tr.Step("first")
	_, _ = tr.Write(bytes.Repeat([]byte("x"), MaxTranscript)) //nolint:errcheck // a transcript never refuses
	tr.Step("last")

	got := tr.Bytes()
	if !bytes.HasPrefix(got, []byte("== (earlier output let go)\n")) {
		t.Fatalf("a transcript past its bound begins %q, want it to say earlier output was let go", got[:min(40, len(got))])
	}

	kept := bytes.TrimPrefix(got, []byte("== (earlier output let go)\n"))
	if len(kept) != MaxTranscript || !bytes.HasSuffix(kept, []byte("== last\n")) || bytes.Contains(kept, []byte("first")) {
		t.Fatalf("a transcript past its bound keeps %d bytes ending %q, want its last %d ending with the last step",
			len(kept), kept[max(0, len(kept)-10):], MaxTranscript)
	}

	var none *Transcript

	none.Step("nothing")

	if n, err := none.Write([]byte("nothing")); n != 7 || err != nil || none.Bytes() != nil {
		t.Fatalf("a nil transcript took a write as %d, %v and holds %q, want it to keep nothing", n, err, none.Bytes())
	}
}

// A TRANSCRIPT IS KEPT ROOT'S ALONE, AND ITS TAIL READ BOUNDED: none for one never written, and a
// directory where it belongs is an error, never an empty transcript.
func TestATranscriptIsKeptAndItsTailRead(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "golden-build.log")

	if got, err := ReadTranscriptTail(path, 8); got != nil || err != nil {
		t.Fatalf("a transcript never written reads %q, %v, want none", got, err)
	}

	var tr Transcript
	_, _ = tr.Write([]byte("0123456789")) //nolint:errcheck // a transcript never refuses

	if err := WriteTranscript(path, &tr); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode().Perm() != 0o600 {
		t.Fatalf("the transcript is %v, want root's alone", info.Mode())
	}

	if got, err := ReadTranscriptTail(path, 4); string(got) != "6789" || err != nil {
		t.Fatalf("the transcript's last 4 bytes read %q, %v, want 6789", got, err)
	}

	if got, err := ReadTranscriptTail(path, 64); string(got) != "0123456789" || err != nil {
		t.Fatalf("a transcript shorter than the tail asked reads %q, %v, want it whole", got, err)
	}

	notFile := filepath.Join(dir, "a-directory")
	if err := os.Mkdir(notFile, 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := ReadTranscriptTail(notFile, 4); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("a directory where the transcript belongs read as %v, want it refused as not a regular file", err)
	}
}

// WHAT A BUILD DID IS IN ITS TRANSCRIPT, STEP BY STEP, and where its stack failed after it came
// up, what the stack held then: the warm-up's failure, and the services as docker last said they
// were for a wait that gave up.
func TestABuildsTranscriptSaysWhereItFailed(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		mutate    func(*stackGuest)
		ctx       func(context.Context) (context.Context, context.CancelFunc)
		why       string
		says      []string
		diagnosed bool
	}{
		"a warm-up that failed": {
			mutate:    func(g *stackGuest) { g.warmErr = errors.New("exit status 3") },
			why:       guesthold.RefusedBuild,
			says:      []string{"== starting dockerd\n", "== running the warm-up\n", "== the warm-up failed: exit status 3\n"},
			diagnosed: true,
		},
		"a service never healthy": {
			mutate: func(g *stackGuest) { g.docker.made[0].Health = "starting" },
			ctx: func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithTimeout(ctx, 50*time.Millisecond)
			},
			why: guesthold.RefusedTimedOut,
			says: []string{"== waiting for every service to be healthy\n", "== the services as docker last said they were\n",
				"   db (health check: compose): running (exit 0), starting\n"},
			diagnosed: true,
		},
		"a one-shot that failed": {
			mutate: func(g *stackGuest) { g.docker.made[2].ExitCode = 1 },
			why:    guesthold.RefusedUnhealthy,
			says: []string{"== the services as docker last said they were\n",
				"   migrate (health check: exited): exited (exit 1), no healthcheck of its own\n"},
			diagnosed: true,
		},
		"compose up that failed": {
			mutate:    func(g *stackGuest) { g.docker.upErr = errors.New("pull access denied") },
			why:       guesthold.RefusedBuild,
			says:      []string{"== bringing the compose project up\n"},
			diagnosed: true,
		},
		"a stack that came up": {
			why:  "",
			says: []string{"== emptying the checkout and recording the golden\n"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			g := aStackGuest()
			if c.mutate != nil {
				c.mutate(g)
			}

			var tr Transcript

			ctx := WithTranscript(t.Context(), &tr)
			if c.ctx != nil {
				var cancel context.CancelFunc
				ctx, cancel = c.ctx(ctx)
				defer cancel()
			}

			diagnosed := false
			steps := g.steps()
			steps.Diagnose = func(ctx context.Context, compose goldenspec.Compose, checkout string) {
				diagnosed = compose.Project == "app" && checkout == theCheckout && TranscriptOf(ctx) == &tr
			}

			if why := bringUp(ctx, aStackSpec(t), theCheckout, aCommit, steps); why != c.why {
				t.Fatalf("bringUp = %q, want %q", why, c.why)
			}

			got := string(tr.Bytes())
			for _, line := range c.says {
				if !strings.Contains(got, line) {
					t.Errorf("the transcript does not say %q:\n%s", line, got)
				}
			}

			if diagnosed != c.diagnosed {
				t.Errorf("the stack was diagnosed %t, want %t", diagnosed, c.diagnosed)
			}
		})
	}
}

// A BUILD'S OWN STEPS BEFORE ITS STACK ARE IN ITS TRANSCRIPT TOO: the token's wait, the clone and
// how it ended, the declaration's read, and why a declaration was not the one admitted.
func TestABuildsTranscriptSaysItsCloneAndDeclaration(t *testing.T) {
	t.Parallel()

	g := aGuest()
	steps := g.steps()
	steps.ReadFile = func(context.Context, string, string, string) ([]byte, error) { return []byte("other"), nil }

	var tr Transcript

	o := Build(WithTranscript(t.Context(), &tr), aRequest(), theCheckout, steps)
	if o.State != Failed || o.Reason != guesthold.RefusedBuild {
		t.Fatalf("a build of another declaration is %+v, want failed for its build", o)
	}

	got := string(tr.Bytes())
	for _, line := range []string{"== waiting for the build's token\n", "== cloning ", "== the clone ended cloned\n",
		"== reading .billet/golden.yaml at the commit\n", "== the declaration at the commit is not the one admitted\n"} {
		if !strings.Contains(got, line) {
			t.Errorf("the transcript does not say %q:\n%s", line, got)
		}
	}
}
