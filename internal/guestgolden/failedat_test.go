package guestgolden

import (
	"context"
	"errors"
	"testing"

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

	if got := transcript.FailedAt(); got != "bringing the compose project up" {
		t.Errorf("the build says it failed at %q, want the compose up", got)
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
