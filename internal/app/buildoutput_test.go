package app

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// buildOutput is what the harness's golden kept of what its build said.
func (h *appBuild) buildOutput(t *testing.T, id string) string {
	t.Helper()

	output, recordedAt, err := h.a.GoldenBuildOutput(t.Context(), id)
	if err != nil {
		t.Fatalf("GoldenBuildOutput: %v", err)
	}

	if output != "" && recordedAt == "" {
		t.Fatalf("golden %s kept what its build said with no time", id)
	}

	return output
}

// A BUILD UNFIT AT ITS HOLD KEEPS WHAT IT SAID BESIDE ITS FAILURE, in the transaction that fails
// it, for its owner to read; its failure points at it (#1868).
func TestABuildUnfitAtItsHoldKeepsWhatItSaid(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t)
	g, _ := h.request(t)

	h.launchAndHear(t)
	h.pass(t)

	const said = "== running the warm-up\n== the warm-up's output, as its journal holds it\nnpm ERR! missing script: seed\n"

	h.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitBuild, Output: said})
	h.pass(t)

	got := h.golden(t, g.ID)
	// POINTED AT WHAT IT SAID (#1868), which its owner reads with goldens show.
	if got.State != workspace.GoldenFailed ||
		got.Detail != "its guest refused at its hold: build; see what its build said, in billet workspaces goldens show" {
		t.Errorf("the golden is %s (%q), want failed for its build, pointing at what it said", got.State, got.Detail)
	}

	if output := h.buildOutput(t, g.ID); output != said {
		t.Errorf("the golden kept %q of what its build said, want %q", output, said)
	}
}

// THE WITHHOLDING IS ALWAYS SAID, its failure's detail cut to make room beside a long one: an
// owner shown neither what the build said nor why would read it as a build that said nothing.
func TestAWithheldOutputIsSaidBesideALongDetail(t *testing.T) {
	t.Parallel()

	// NAMES THAT FIT 512 BYTES AND NOT 512 LESS THE WITHHOLDING'S SENTENCE, so its room is taken
	// from the names, which are counted, never cut.
	long := make([]string, nodeapi.MaxHoldRefused)
	for i := range long {
		long[i] = fmt.Sprintf("%d%s.example", i, strings.Repeat("a", 52))
	}

	h := newAppBuild(t)
	g, _ := h.request(t)

	h.launchAndHear(t)
	h.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitBuild, Refused: long,
		RefusedIncomplete: true, Output: "token: ghp_anything\n"})
	h.pass(t)

	got := h.golden(t, g.ID)
	if !strings.HasSuffix(got.Detail, "; and perhaps others; what its build said is withheld, since it could carry a token") ||
		len(got.Detail) > 512 || !utf8.ValidString(got.Detail) || strings.Count(got.Detail, `"`)%2 != 0 ||
		!strings.Contains(got.Detail, " more; and perhaps others") {
		t.Errorf("the golden says %q (%d bytes), want whole names counted and the withholding said within what a "+
			"golden keeps", got.Detail, len(got.Detail))
	}

	if output := h.buildOutput(t, g.ID); output != "" {
		t.Errorf("the golden kept %q, want what its build said withheld", output)
	}
}

// WHAT A BUILD SAID IS WITHHELD WHOLE WHERE IT COULD CARRY A TOKEN, and its failure says so: one
// holding a run of the bearer the build was handed, one shaped as GitHub's tokens are, or any
// where the build was handed a token this controller did not mint.
func TestWhatABuildSaidIsWithheldWhereItCouldCarryAToken(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		said  func(bearer string) string
		other bool
	}{
		"a run of its bearer": {said: func(bearer string) string {
			body := strings.TrimPrefix(bearer, "ghs_")

			return "== cloning\nfatal: auth " + body[3:13] + " refused\n"
		}},
		"a token's shape":            {said: func(string) string { return "token: ghp_anything\n" }},
		"another controller's token": {said: func(string) string { return "npm ERR! missing script\n" }, other: true},
	} {
		h := newAppBuild(t)

		h.access.mu.Lock()
		h.access.body = "OUTPUTBUILDTOKEN0123456789abcdefgh"
		h.access.mu.Unlock()

		g, _ := h.request(t)

		h.launchAndHear(t)
		h.pass(t)

		bearer := h.carried()
		if bearer == "" {
			t.Fatalf("%s: no poll carried the build's token", name)
		}

		recorded := h.access.pushed(t, bearer)
		if c.other {
			recorded = nodeapi.PushedToken{Fingerprint: agentauth.TokenFingerprint("ghs_ANOTHERCONTROLLERS"),
				ExpiresAt: recorded.ExpiresAt}
		}

		h.holdAnswers(&nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitBuild,
			Tokens: []nodeapi.PushedToken{recorded}, TokenHeld: true, Output: c.said(bearer)})
		h.pass(t)

		got := h.golden(t, g.ID)
		if got.State != workspace.GoldenFailed ||
			!strings.HasSuffix(got.Detail, "; what its build said is withheld, since it could carry a token") {
			t.Errorf("%s: the golden is %s (%q), want failed saying what its build said is withheld", name,
				got.State, got.Detail)
		}

		if output := h.buildOutput(t, g.ID); output != "" {
			t.Errorf("%s: the golden kept %q, want what its build said withheld", name, output)
		}
	}
}
