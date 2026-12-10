package guestgolden

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/goldenspec"
)

// A DIAGNOSED FAILURE NAMES THE STEP IT FAILED AT, NOT ITS DIAGNOSIS'S (#1866's follow-up): a
// stack whose compose up failed is diagnosed, and the diagnosis begins steps of its own, yet the
// step the build says it failed at is the compose up, so the transcript's last line, which is
// what its hold answers, names it.
func TestADiagnosedFailureNamesTheStepItFailedAt(t *testing.T) {
	t.Parallel()

	g := aStackGuest()
	g.docker.upErr = errors.New("compose ended: exit status 1")

	steps := g.steps()
	steps.Diagnose = func(ctx context.Context, _ goldenspec.Compose, _ string) {
		TranscriptOf(ctx).Step("docker compose logs")
		TranscriptOf(ctx).Step("docker compose ps --all")
	}

	var transcript Transcript

	ctx := WithTranscript(t.Context(), &transcript)

	if why := bringUp(ctx, aStackSpec(t), theCheckout, aCommit, steps); why == "" {
		t.Fatal("a stack whose compose up failed was brought up")
	}

	if got := transcript.FailedAt(); got != "bringing the warm services up" {
		t.Errorf("the build says it failed at %q, want the warm services' up", got)
	}
}

// A FAILURE NOT DIAGNOSED NAMES THE STEP BEGUN LAST, and a nil transcript names nothing.
func TestAnUndiagnosedFailureNamesTheStepBegunLast(t *testing.T) {
	t.Parallel()

	var transcript Transcript

	transcript.Step("running the warm-up")

	if got := transcript.FailedAt(); got != "running the warm-up" {
		t.Errorf("the build says it failed at %q, want the step begun last", got)
	}

	transcript.MarkFailed()
	transcript.Step("a step after")
	transcript.MarkFailed()

	if got := transcript.FailedAt(); got != "running the warm-up" {
		t.Errorf("the build says it failed at %q, want the first step marked", got)
	}

	var none *Transcript

	none.MarkFailed()

	if got := none.FailedAt(); got != "" {
		t.Errorf("a nil transcript names %q", got)
	}
}

// THE FAILED STEP'S OWN LAST WORDS ARE KEPT FROM ITS MARK (#1875): its last MaxStepSaidLines lines,
// whole, none of its mark's line, and nothing a diagnosis said after it; unmarked, the step begun
// last's; and a nil transcript keeps none.
func TestTheFailedStepsOwnLastWordsAreKeptFromItsMark(t *testing.T) {
	t.Parallel()

	var transcript Transcript

	transcript.Step("bringing the compose project up")

	for i := range MaxStepSaidLines + 2 {
		_, _ = fmt.Fprintf(&transcript, "line %d\n", i)
	}

	_, _ = fmt.Fprint(&transcript, "Error response from daemon: error mounting to rootfs at /root/.aws/config\n")

	transcript.MarkFailed()
	transcript.Step("docker compose logs")
	// MORE THAN THE STEP SAID, A LINE A WRITE, so words the mark shared with what follows it would be
	// written over in place.
	for range 3 * MaxStepSaidLines {
		_, _ = fmt.Fprint(&transcript, "a diagnosis line\n")
	}

	said := transcript.FailedSaid()
	lines := strings.Split(strings.TrimSuffix(said, "\n"), "\n")

	if len(lines) != MaxStepSaidLines || lines[len(lines)-1] != "Error response from daemon: error mounting to rootfs at /root/.aws/config" ||
		lines[0] != "line 3" || strings.Contains(said, "==") || strings.Contains(said, "diagnosis") {
		t.Fatalf("the failed step's last words are %q; want its last %d lines, ending with the daemon's error",
			said, MaxStepSaidLines)
	}

	// WITHIN ITS BYTES: a line the bound cut into keeps its tail, said cut, before what follows it,
	// with or without its newline; a cut just after a newline keeps whole lines.
	for name, tc := range map[string]struct{ wrote, want string }{
		"a cut line before the last": {strings.Repeat("x", 3*MaxStepSaid) + "\nthe last line\n",
			"…" + strings.Repeat("x", MaxStepSaid-len("\nthe last line\n")) + "\nthe last line\n"},
		"a cut after a newline":  {"a\n" + strings.Repeat("z", MaxStepSaid-1) + "\n", strings.Repeat("z", MaxStepSaid-1) + "\n"},
		"one long line":          {"y" + strings.Repeat("x", 3*MaxStepSaid) + "\n", "…" + strings.Repeat("x", MaxStepSaid-1) + "\n"},
		"one long line, unended": {"y" + strings.Repeat("x", 3*MaxStepSaid), "…" + strings.Repeat("x", MaxStepSaid) + "\n"},
		// EXACTLY THE BOUND, never cut: its first line is whole.
		"exactly the bound": {"first\n" + strings.Repeat("z", MaxStepSaid-7) + "\n",
			"first\n" + strings.Repeat("z", MaxStepSaid-7) + "\n"},
	} {
		var long Transcript

		long.Step("building the image")

		// IN TWO WRITES WHERE IT HAS A FIRST LINE, so a cut is told across them.
		if first, rest, ok := strings.Cut(tc.wrote, "\n"); ok && len(first) < 8 {
			_, _ = fmt.Fprint(&long, first+"\n")
			_, _ = fmt.Fprint(&long, rest)
		} else {
			_, _ = fmt.Fprint(&long, tc.wrote)
		}

		long.MarkFailed()

		if got := long.FailedSaid(); got != tc.want {
			t.Errorf("%s: the step's last words are %q (%d bytes); want %d bytes", name, got, len(got), len(tc.want))
		}
	}

	// A CUT JUST AFTER A NEWLINE AMONG SMALL WRITES keeps the line that follows it whole.
	var small Transcript

	small.Step("building the image")
	_, _ = fmt.Fprint(&small, "ab\ncd")
	_, _ = fmt.Fprint(&small, strings.Repeat("z", MaxStepSaid-3)+"\n")
	small.MarkFailed()

	if got, want := small.FailedSaid(), "cd"+strings.Repeat("z", MaxStepSaid-3)+"\n"; got != want {
		t.Errorf("a cut just after a newline kept %q; want the line after it whole", got)
	}

	// A FAILED PROGRAM'S LONG LAST LINE KEEPS ITS TAIL, though its ending follows it.
	var ended Transcript

	ended.Step("bringing the compose project up")
	_, _ = fmt.Fprint(&ended, strings.Repeat("x", 3000)+"\n")
	ended.Ended("docker ended: exit status 1")
	ended.MarkFailed()

	if got, tail := ended.FailedSaid(), "\n== docker ended: exit status 1\n"; got != "…"+strings.Repeat("x", MaxStepSaid-len(tail))+tail {
		t.Errorf("a failed program's long last line was kept as %q; want its tail, then its ending", got)
	}

	// A LONG LINE WRITTEN IN PIECES IS HELD TO THE BOUND AS ONE WRITTEN WHOLE.
	var pieces Transcript

	pieces.Step("building the image")

	for range 3 * MaxStepSaid / 100 {
		_, _ = fmt.Fprint(&pieces, strings.Repeat("x", 100))
	}

	_, _ = fmt.Fprint(&pieces, "\n")
	pieces.MarkFailed()

	if got := pieces.FailedSaid(); got != "…"+strings.Repeat("x", MaxStepSaid-1)+"\n" {
		t.Errorf("a long line written in pieces was kept as %d bytes; want its last %d, said cut", len(got), MaxStepSaid)
	}

	// NOTHING OF THE STEP BEFORE IT: a step's words begin at its mark; and a failure not marked
	// repeats nothing, its step's words already the transcript's last.
	var quiet Transcript

	quiet.Step("an earlier step")
	_, _ = fmt.Fprint(&quiet, "the earlier step's words\n")
	quiet.Step("a step that said nothing")

	var unmarked Transcript

	unmarked.Step("running the warm-up")
	_, _ = fmt.Fprint(&unmarked, "npm ERR! code E403\n")

	if got := unmarked.FailedSaid(); got != "" {
		t.Fatalf("a failure not marked repeated %q", got)
	}

	quiet.MarkFailed()

	if got := quiet.FailedSaid(); got != "" {
		t.Fatalf("a step that said nothing said %q", got)
	}

	var none *Transcript

	if got := none.FailedSaid(); got != "" {
		t.Fatalf("a nil transcript said %q", got)
	}
}

// A STACK THAT WAS NOT HEALTHY FAILED AT ITS WAIT FOR HEALTH (#1875), never at the description of
// its services that follows, which begins a step of its own.
func TestAnUnhealthyStackFailedAtItsWaitForHealth(t *testing.T) {
	t.Parallel()

	for name, mutate := range map[string]func(*stackGuest){
		"a warm service that died": func(g *stackGuest) { g.docker.made[0].State = "exited" },
		// ITS BOUND PASSED, never healthy.
		"a warm service never healthy": func(g *stackGuest) { g.docker.made[0].Health = "starting" },
	} {
		g := aStackGuest()
		mutate(g)

		steps := g.steps()
		steps.Diagnose = func(ctx context.Context, _ goldenspec.Compose, _ string) {
			TranscriptOf(ctx).Step("docker compose logs")
		}

		var transcript Transcript

		ctx, cancel := context.WithTimeout(WithTranscript(t.Context(), &transcript), 300*time.Millisecond)

		why := bringUp(ctx, aStackSpec(t), theCheckout, aCommit, steps)

		cancel()

		if why == "" {
			t.Fatalf("%s: the stack was brought up", name)
		}

		if got := transcript.FailedAt(); got != "waiting for the warm services to be healthy" {
			t.Errorf("%s: the build says it failed at %q, want its wait for health", name, got)
		}
	}
}
