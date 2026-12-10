package guest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/guestgolden"
	"github.com/junioryono/billet/internal/guesthold"
)

// A BUILD'S WARM-UP SAYS WHAT IT WROTE: once its service is stopped, its journal's lines are read
// into the build's transcript, by the unit the warm-up ran as; a warm-up outside a build (a
// workspace's setup) carries no transcript, and nothing is read.
func TestAWarmUpsOutputReachesTheBuildsTranscript(t *testing.T) {
	t.Parallel()

	for name, transcript := range map[string]*guestgolden.Transcript{"a build": {}, "a workspace's setup": nil} {
		var calls [][]string

		run := func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, append([]string{name}, args...))

			switch {
			case name == "/usr/bin/systemd-run":
				return nil, errors.New("exit status 1")
			case len(args) > 0 && args[0] == "show":
				return []byte("failed\n"), nil
			case name == "/usr/bin/journalctl":
				return []byte("npm ERR! missing script: seed\n"), nil
			}

			return nil, nil
		}

		ctx := t.Context()
		if transcript != nil {
			ctx = guestgolden.WithTranscript(ctx, transcript)
		}

		if err := warmUp(ctx, run, []string{"make", "seed"}, "/work/acme/web", currentAccount(t), nil); err == nil {
			t.Fatalf("%s: a failed warm-up answered nil", name)
		}

		unit := ""

		for _, a := range calls[0] {
			if u, ok := strings.CutPrefix(a, "--unit="); ok {
				unit = u
			}
		}

		if transcript == nil {
			if len(calls) != 3 {
				t.Errorf("%s: the warm-up ran %q, want no journal read without a transcript", name, calls)
			}

			continue
		}

		want := []string{"/usr/bin/journalctl", "--unit=" + unit, "--output=cat", "--no-pager", "--lines=" + warmUpLines}
		if len(calls) != 4 || !slices.Equal(calls[3], want) {
			t.Fatalf("%s: the warm-up ran %q, want its journal read last as %q", name, calls, want)
		}

		if got := string(transcript.Bytes()); !strings.Contains(got, "== the warm-up's output, as its journal holds it\n"+
			"npm ERR! missing script: seed\n") {
			t.Errorf("%s: the transcript is %q, want the warm-up's journal in it", name, got)
		}
	}
}

// WHAT A PROGRAM THE BUILD RUNS WRITES TO ITS ERROR STREAM GOES TO THE BUILD'S TRANSCRIPT, with
// how it ended, and nowhere else: billet's own error names the program alone.
func TestAProgramsErrorStreamReachesTheBuildsTranscript(t *testing.T) {
	t.Parallel()

	var transcript guestgolden.Transcript

	ctx := guestgolden.WithTranscript(t.Context(), &transcript)

	_, err := runBounded(ctx, "/", nil, "/bin/sh", "-c", "echo out; echo 'compose: no such service' >&2; exit 3")
	if err == nil || strings.Contains(err.Error(), "no such service") {
		t.Fatalf("runBounded = %v, want a failure that quotes nothing the program wrote", err)
	}

	got := string(transcript.Bytes())
	if !strings.Contains(got, "compose: no such service\n== sh ended: exit status 3\n") || strings.Contains(got, "out\n") {
		t.Errorf("the transcript is %q, want the error stream and how it ended, and not the standard output", got)
	}

	if _, err := runBounded(t.Context(), "/", nil, "/bin/sh", "-c", "echo quiet >&2"); err != nil {
		t.Fatalf("a program run outside a build: %v", err)
	}
}

// A FAILED BUILD KEEPS ITS TRANSCRIPT, ENDING WITH WHY, and a build that built keeps none, so no
// golden carries one into its forks.
func TestOnlyAFailedBuildKeepsItsTranscript(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)

	for name, c := range map[string]struct {
		outcome guestgolden.Outcome
		kept    bool
	}{
		"failed": {outcome: guestgolden.Outcome{State: guestgolden.Failed, Reason: guesthold.RefusedUnhealthy}, kept: true},
		"built": {outcome: guestgolden.Outcome{State: guestgolden.Built, Commit: strings.Repeat("a", 40),
			Digest: "sha256:" + strings.Repeat("b", 64)}},
	} {
		path := filepath.Join(t.TempDir(), "golden-build.log")

		var transcript guestgolden.Transcript

		transcript.Step("bringing the compose project up")
		keepTranscript(path, &transcript, c.outcome, log)

		raw, err := os.ReadFile(path)

		switch {
		case c.kept && (err != nil ||
			!bytes.HasSuffix(raw, []byte("== the build failed: unhealthy, at the step \"bringing the compose project up\"\n"))):
			t.Errorf("%s: the transcript kept is %q, %v, want it ending with why", name, raw, err)
		case !c.kept && !errors.Is(err, os.ErrNotExist):
			t.Errorf("%s: a build that built kept %q, %v, want nothing", name, raw, err)
		}
	}
}

// THE HOLD ANSWERS A FAILED BUILD'S TRANSCRIPT'S LAST guesthold.MaxOutput BYTES, and none where
// there is none or it cannot be read.
func TestTheHoldAnswersTheTranscriptsTail(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)
	dir := t.TempDir()
	path := filepath.Join(dir, "golden-build.log")

	if got := transcriptOutput(path, log)(); got != nil {
		t.Fatalf("no transcript answered %q, want none", got)
	}

	body := append([]byte("early"), bytes.Repeat([]byte("z"), guesthold.MaxOutput)...)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}

	if got := transcriptOutput(path, log)(); len(got) != guesthold.MaxOutput || bytes.Contains(got, []byte("early")) {
		t.Fatalf("the hold answered %d bytes, want the transcript's last %d", len(got), guesthold.MaxOutput)
	}

	if got := transcriptOutput(dir, log)(); got != nil {
		t.Fatalf("a directory where the transcript belongs answered %q, want none", got)
	}
}

// WHAT THE FAILED STEP SAID SURVIVES ITS DIAGNOSIS (#1875): a diagnosis longer than the output the
// hold answers pushes the step's own error out of it, yet the step's last words follow the build's
// last line, inside the hold's answer.
func TestTheFailedStepsWordsSurviveItsDiagnosis(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)
	path := filepath.Join(t.TempDir(), "golden-build.log")

	var transcript guestgolden.Transcript

	transcript.Step("bringing the compose project up")
	_, _ = fmt.Fprint(&transcript, "Error response from daemon: error mounting to rootfs at /root/.aws/config\n")
	transcript.MarkFailed()
	transcript.Step("docker compose logs")
	_, _ = fmt.Fprint(&transcript, strings.Repeat("a container's line\n", 2*guesthold.MaxOutput/19))

	keepTranscript(path, &transcript, guestgolden.Outcome{State: guestgolden.Failed, Reason: guesthold.RefusedUnhealthy}, log)

	got := transcriptOutput(path, log)()
	want := "== what the step it failed at said last:\n" +
		"Error response from daemon: error mounting to rootfs at /root/.aws/config\n" +
		"== the build failed: unhealthy, at the step \"bringing the compose project up\"\n"

	if !bytes.HasSuffix(got, []byte(want)) {
		t.Fatalf("the hold answered %d bytes ending %q; want them ending with the step's words and the "+
			"build's last line", len(got), got[max(0, len(got)-300):])
	}

	// A FAILURE NOT DIAGNOSED, its step never marked, repeats nothing: its step's words are already
	// what comes before its last line.
	unmarked := filepath.Join(t.TempDir(), "golden-build.log")

	var warmUp guestgolden.Transcript

	warmUp.Step("running the warm-up")
	_, _ = fmt.Fprint(&warmUp, "npm ERR! code E403\n")

	keepTranscript(unmarked, &warmUp, guestgolden.Outcome{State: guestgolden.Failed, Reason: guesthold.RefusedUnhealthy}, log)

	if got := transcriptOutput(unmarked, log)(); !bytes.HasSuffix(got,
		[]byte("npm ERR! code E403\n== the build failed: unhealthy, at the step \"running the warm-up\"\n")) {
		t.Fatalf("an undiagnosed failure's output is %q; want its step's words and then its last line alone", got)
	}
}

// A PROGRAM THAT FAILED ENDS NO STEP (#1875): compose's own error, written to the transcript by the
// one runner of the build's programs, is still its step's when the failure is marked, and the step
// the build failed at is the compose up, not the program's ending.
func TestAFailedProgramsErrorIsItsStepsWhenMarked(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	docker := filepath.Join(dir, "docker")

	if err := forkSafeWriteFile(docker, []byte("#!/bin/sh\n"+
		"echo 'Error response from daemon: error mounting to rootfs at /root/.aws/config' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	var transcript guestgolden.Transcript

	ctx := guestgolden.WithTranscript(t.Context(), &transcript)

	transcript.Step("bringing the compose project up")

	if err := (&dockerCLI{bin: docker, checkout: dir}).Up(ctx); err == nil {
		t.Fatal("a compose up that exited 1 came up")
	}

	transcript.MarkFailed()
	transcript.Step("docker compose logs")

	if got := transcript.FailedAt(); got != "bringing the compose project up" {
		t.Errorf("the build failed at %q; want the compose up", got)
	}

	if got := transcript.FailedSaid(); !strings.Contains(got, "error mounting to rootfs at /root/.aws/config\n") ||
		!strings.Contains(got, "== docker ended: exit status 1\n") {
		t.Errorf("the failed step said %q; want compose's error and its ending", got)
	}
}
