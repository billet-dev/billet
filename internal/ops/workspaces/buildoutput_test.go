package workspaces

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// GOLDENS SHOW SAYS WHAT A FAILED BUILD SAID, LABELLED AS ITS GUEST'S: a label naming it the
// guest's own report with how many lines it kept and when, then every line marked and indented,
// a control character a guest wrote replaced so it moves no terminal; nothing for a golden that
// kept none.
func TestGoldensShowSaysWhatAFailedBuildSaid(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	printBuildOutput(&out, "== running the warm-up\n\tnpm ERR!\x1b[2J missing\x7f script\u009b\u202e\n", "2026-12-09T09:16:38Z")

	const want = "  build output: what its build said, its last 2 lines, kept at 2026-12-09T09:16:38Z; the guest's " +
		"own report, not billet's:\n" +
		"    | == running the warm-up\n" +
		"    | \tnpm ERR!\ufffd[2J missing\ufffd script\ufffd\ufffd\n"

	if got := out.String(); got != want {
		t.Errorf("goldens show said:\n%s\nwant:\n%s", got, want)
	}

	out.Reset()
	printBuildOutput(&out, "", "")

	if out.Len() != 0 {
		t.Errorf("a golden that kept nothing printed %q", out.String())
	}
}

// GOLDENS SHOW PRINTS WHAT THE LEDGER KEPT OF A FAILED BUILD, after the golden itself: showGolden
// reads it from the ledger and hands it to printBuildOutput.
func TestGoldensShowReadsWhatAFailedBuildSaid(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("workspaces.go")
	if err != nil {
		t.Fatal(err)
	}

	body := string(src)

	start := strings.Index(body, "func showGolden(")
	if start < 0 {
		t.Fatal("workspaces.go holds no showGolden")
	}

	end := strings.Index(body[start:], "\n}\n")
	if end < 0 {
		t.Fatal("showGolden has no end")
	}

	show := body[start : start+end]
	printed := strings.Index(show, "printGolden(env.Stdout, g)")
	read := strings.Index(show, "a.GoldenBuildOutput(ctx, id)")
	shown := strings.Index(show, "printBuildOutput(env.Stdout, output, recordedAt)")

	if printed < 0 || read < printed || shown < read {
		t.Errorf("showGolden does not print the golden, then read and print what its build said:\n%s", show)
	}
}
