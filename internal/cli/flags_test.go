package cli

import (
	"flag"
	"io"
	"testing"
	"time"
)

// A SPAN FLAG KEEPS ITS DEFAULT UNTIL GIVEN, READS DAYS OR A DURATION INTO WHERE IT IS KEPT,
// WRITES ITSELF BACK AS AN OPERATOR WOULD, AND REFUSES WHAT IS NOT A SPAN (#1885).
func TestASpanFlagReadsDaysIntoWhereItIsKept(t *testing.T) {
	t.Parallel()

	fs := NewFlagSet("t", io.Discard)
	since := Span(fs, "since", 24*time.Hour, "")
	kept := 7 * 24 * time.Hour
	SpanVar(fs, &kept, "window", "")

	if *since != 24*time.Hour || kept != 7*24*time.Hour {
		t.Fatalf("the defaults are %s and %s, want 24h and 7d", *since, kept)
	}

	if got := fs.Lookup("window").DefValue; got != "7d" {
		t.Errorf("the default is written %q, want 7d", got)
	}

	if err := fs.Parse([]string{"--since", "14d", "--window", "36h"}); err != nil {
		t.Fatal(err)
	}

	if *since != 14*24*time.Hour || kept != 36*time.Hour {
		t.Errorf("read %s and %s, want 14d and 36h", *since, kept)
	}

	if err := flagSetWithSpan().Parse([]string{"--since", "soon"}); err == nil {
		t.Error("a span written soon was read")
	}
}

// flagSetWithSpan is a flag set with one span flag, for a refusal.
func flagSetWithSpan() *flag.FlagSet {
	fs := NewFlagSet("t", io.Discard)
	Span(fs, "since", time.Hour, "")

	return fs
}

// A SPAN IS DAYS OR A GO DURATION AND IS POSITIVE; ANYTHING ELSE IS REFUSED, not read as
// nothing, which would report every job or none.
func TestASpanIsDaysOrADuration(t *testing.T) {
	t.Parallel()

	for text, want := range map[string]time.Duration{
		"14d": 14 * 24 * time.Hour, "1d": 24 * time.Hour, "36h": 36 * time.Hour, "90m": 90 * time.Minute,
	} {
		if got, err := ParseSpan(text); err != nil || got != want {
			t.Errorf("%q = %s, %v; want %s", text, got, err, want)
		}
	}
	for _, text := range []string{"", "soon", "d", "1.5d", "-1d", "0d", "0s", "-3h", "99999999999d", "106752d", "-106752d", "999999999999999999999d"} {
		if got, err := ParseSpan(text); err == nil {
			t.Errorf("%q = %s, want refused", text, got)
		}
	}
}
