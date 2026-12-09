package workspaces

import (
	"bytes"
	"testing"
)

// GOLDENS SHOW SAYS WHAT A FAILED BUILD SAID, LABELLED AS ITS GUEST'S: a label naming it the
// guest's own report with how many lines it kept and when, then every line marked and indented,
// a control character a guest wrote replaced so it moves no terminal; nothing for a golden that
// kept none.
func TestGoldensShowSaysWhatAFailedBuildSaid(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	printBuildOutput(&out, "== running the warm-up\n\tnpm ERR!\x1b[2J missing script\n", "2026-12-09T09:16:38Z")

	const want = "  build output: what its build said, its last 2 lines, kept at 2026-12-09T09:16:38Z; the guest's " +
		"own report, not billet's:\n" +
		"    | == running the warm-up\n" +
		"    | \tnpm ERR!\ufffd[2J missing script\n"

	if got := out.String(); got != want {
		t.Errorf("goldens show said:\n%s\nwant:\n%s", got, want)
	}

	out.Reset()
	printBuildOutput(&out, "", "")

	if out.Len() != 0 {
		t.Errorf("a golden that kept nothing printed %q", out.String())
	}
}
