package nodeapi

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// ONLY AN UNFIT BUILD SAYS WHAT IT SAID, AS TEXT WITHIN ITS BOUND (VersionBuildOutput): output on
// a held or not-yet answer, past MaxHoldOutput, not valid UTF-8, or holding a control character
// but a newline and a tab, refuses the answer.
func TestOnlyAnUnfitBuildSaysWhatItSaid(t *testing.T) {
	t.Parallel()

	unfit := func(output string) GoldenHold {
		return GoldenHold{State: HoldUnfit, Reason: UnfitBuild, Output: output}
	}

	for name, c := range map[string]struct {
		hold GoldenHold
		ok   bool
	}{
		"unfit, saying lines":          {unfit("== running the warm-up\n\tnpm ERR! exit 1\n"), true},
		"unfit, saying nothing":        {unfit(""), true},
		"unfit, at its bound":          {unfit(strings.Repeat("é", MaxHoldOutput/2)), true},
		"unfit, one byte past it":      {unfit(strings.Repeat("x", MaxHoldOutput+1)), false},
		"unfit, not UTF-8":             {unfit("a\xffb"), false},
		"unfit, an escape":             {unfit("\x1b[2J"), false},
		"unfit, a carriage return":     {unfit("progress\r"), false},
		"unfit, DEL":                   {unfit("a\x7f"), false},
		"unfit, a C1 control":          {unfit("a\u009bb"), false},
		"unfit, a bidi override":       {unfit("a\u202eb"), false},
		"unfit, a zero width":          {unfit("a\u200bb"), false},
		"held, saying something":       {GoldenHold{State: HoldHeld, Output: "x"}, false},
		"not yet, saying something":    {GoldenHold{State: HoldNotYet, Output: "x"}, false},
		"held, saying nothing, as old": {GoldenHold{State: HoldHeld}, true},
	} {
		if err := c.hold.Check(); (err == nil) != c.ok {
			t.Errorf("%s: Check = %v, want ok %t", name, err, c.ok)
		}
	}
}

// WHAT A GUEST ANSWERED BECOMES TEXT THE WIRE CARRIES: every byte that is not UTF-8 and every
// control character but a newline and a tab replaced, and then its last MaxHoldOutput bytes, cut
// at a character's start, so the answer always passes Check.
func TestAGuestsOutputIsMadeTextTheWireCarries(t *testing.T) {
	t.Parallel()

	if got := OutputText([]byte("ok\tline\n\x1b[31mred\x00\xff\u009b\u202e")); got != "ok\tline\n\ufffd[31mred\ufffd\ufffd\ufffd\ufffd" {
		t.Errorf("OutputText = %q", got)
	}

	long := []byte("dropped" + strings.Repeat("é", MaxHoldOutput))

	got := OutputText(long)
	if len(got) > MaxHoldOutput || len(got) < MaxHoldOutput-1 || !utf8.ValidString(got) || strings.Contains(got, "dropped") {
		t.Fatalf("OutputText of %d bytes is %d bytes (valid %t), want its last %d at a character's start",
			len(long), len(got), utf8.ValidString(got), MaxHoldOutput)
	}

	if err := (GoldenHold{State: HoldUnfit, Reason: UnfitBuild, Output: got}).Check(); err != nil {
		t.Fatalf("an output made text is refused: %v", err)
	}

	if OutputText(nil) != "" {
		t.Fatal("no output is not empty text")
	}
}
