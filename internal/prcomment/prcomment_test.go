package prcomment

import (
	"html"
	"regexp"
	"strings"
	"testing"
	"time"
)

// references is a numeric character reference, as Inert writes one.
var references = regexp.MustCompile(`&#\d+;`)

func dur(d time.Duration) *time.Duration { return &d }

// A NAME IS INERT TEXT: nothing in it can make markup, a link, a mention, an issue reference or a table cell.
func TestANameIsInertText(t *testing.T) {
	t.Parallel()

	for name, in := range map[string]string{
		"mention":       "@octocat please look",
		"team mention":  "@acme/security",
		"reference":     "fixes #123 and acme/other#4",
		"link":          "see https://evil.example/x and www.evil.example",
		"markdown link": "[click](https://evil.example)",
		"image":         "![x](https://evil.example/p.png)",
		"html":          "<img src=x onerror=alert(1)><!-- -->",
		"table":         "a | b | c",
		"emphasis":      "**bold** _it_ `code` ~~s~~",
		"line break":    "one\ntwo\r\nthree\u2028four",
		"backslash":     `\@octocat`,
		"entity":        "&#64;octocat &amp;",
	} {
		got := Inert(in)
		// AS MARKUP: with every reference taken out, nothing is left that Markdown or HTML reads.
		bare := references.ReplaceAllString(got, "")
		for _, made := range []string{"[", "]", "<", ">", "|", "*", "`", "~", "\n", "\r", "\\", "&", "\u2028", "!", "#", "@"} {
			if strings.Contains(bare, made) {
				t.Errorf("%s: %q renders %q, which holds %q outside a reference", name, in, got, made)
			}
		}
		// AS TEXT: once its references are resolved, no mention, reference or link is spelled in it.
		text := html.UnescapeString(got)
		for _, made := range []string{"@o", "@a", "#1", "#4", "://", "www.e"} {
			if strings.Contains(text, made) {
				t.Errorf("%s: %q reads %q, which holds %q", name, in, text, made)
			}
		}
	}

	// EACH OF "@#:./" IS FOLLOWED BY A ZERO-WIDTH SPACE, as its reference.
	if got := Inert("@a#1:/."); got != "&#64;&#8203;a&#35;&#8203;1&#58;&#8203;&#47;&#8203;&#46;&#8203;" {
		t.Errorf("Inert(@a#1:/.) = %q", got)
	}

	// WHAT IS SAFE IS KEPT AS IT IS, so a usual name reads as itself.
	if got := Inert("build (ubuntu-24, go_1)"); got != "build (ubuntu-24, go_1)" {
		t.Errorf("a usual name changed: %q", got)
	}
	if got := Inert(" \n "); got != "(none)" {
		t.Errorf("an empty name: %q", got)
	}
	if got := Inert(strings.Repeat("a", 150)); got != strings.Repeat("a", maxName)+"&#8230;" {
		t.Errorf("a long name is not cut at %d: %q", maxName, got)
	}
	if got := Inert("ok\xffok"); got != "ok&#65533;ok" {
		t.Errorf("invalid UTF-8: %q", got)
	}
}

// THE BODY: the marker first, a line of totals over these jobs alone, and a row a job, each state from its
// closed words.
func TestTheBodySaysEachJobInItsClosedWords(t *testing.T) {
	t.Parallel()

	body := Render(Comment{Edge: "https://billet.example.com", Jobs: []Job{
		{Workflow: "ci", Name: "test", Tier: "linux-4", State: Finished, Result: "succeeded",
			Wait: dur(1500 * time.Millisecond), Run: dur(95 * time.Second), Lease: "lease-1"},
		{Workflow: "ci", Name: "build", Tier: "linux-4", State: Finished, Result: "failure", Disrupted: true,
			Rerun: true, Lease: "lease-2"},
		{Workflow: "ci", Name: "lint", Tier: "linux-2", State: Finished, Result: "some new word", Lease: "lease-3"},
		{Workflow: "e2e", Name: "suite", Tier: "linux-8", State: Running, Wait: dur(-time.Second), Lease: "bad/lease"},
		{Workflow: "e2e", Name: "late", Tier: "linux-8", State: "", Lease: "lease-5"},
	}})

	if !strings.HasPrefix(body, Marker+"\n") {
		t.Fatalf("the body does not open with the marker:\n%s", body)
	}
	for _, want := range []string{
		"**billet** ran 5 jobs of this pull request: 1 succeeded, 1 failed, 1 finished (other), 1 running, 1 unknown.",
		"| ci | [build](https://billet.example.com/jobs/lease-2) | linux-4 | failed, disrupted by billet, re-run | not measured | not measured |",
		"| ci | [test](https://billet.example.com/jobs/lease-1) | linux-4 | succeeded | 2s | 1m35s |",
		"| ci | [lint](https://billet.example.com/jobs/lease-3) | linux-2 | finished (other) |",
		"| e2e | suite | linux-8 | running | not measured | not measured |",
		"| e2e | [late](https://billet.example.com/jobs/lease-5) | linux-8 | unknown |",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the body does not say %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "some new word") {
		t.Errorf("a result outside the closed set was shown:\n%s", body)
	}

	// ORDERED BY WORKFLOW AND NAME, so one set of jobs is one body whatever order it was read in.
	if strings.Index(body, "[build]") > strings.Index(body, "[lint]") ||
		strings.Index(body, "[lint]") > strings.Index(body, "[test]") || strings.Index(body, "[test]") > strings.Index(body, "late") {
		t.Errorf("the rows are not ordered by workflow and name:\n%s", body)
	}
	reversed := Render(Comment{Edge: "https://billet.example.com", Jobs: []Job{
		{Workflow: "e2e", Name: "late", Tier: "linux-8", State: "", Lease: "lease-5"},
		{Workflow: "e2e", Name: "suite", Tier: "linux-8", State: Running, Wait: dur(-time.Second), Lease: "bad/lease"},
		{Workflow: "ci", Name: "lint", Tier: "linux-2", State: Finished, Result: "some new word", Lease: "lease-3"},
		{Workflow: "ci", Name: "build", Tier: "linux-4", State: Finished, Result: "failure", Disrupted: true,
			Rerun: true, Lease: "lease-2"},
		{Workflow: "ci", Name: "test", Tier: "linux-4", State: Finished, Result: "succeeded",
			Wait: dur(1500 * time.Millisecond), Run: dur(95 * time.Second), Lease: "lease-1"},
	}})
	if reversed != body || Hash(reversed) != Hash(body) {
		t.Error("the same jobs in another order render another body")
	}
}

// A LINK IS WRITTEN ONLY TO AN HTTPS ORIGIN, for a lease shaped as billet's.
func TestAJobIsLinkedOnlyOnAnHTTPSOrigin(t *testing.T) {
	t.Parallel()

	for edge, linked := range map[string]bool{
		"https://billet.example.com":       true,
		"":                                 false,
		"http://billet.example.com":        false,
		"https://":                         false,
		"https://billet.example.com/path":  false,
		"https://a@billet.example.com":     false,
		"https://billet.example.com)[x](y": false,
	} {
		body := Render(Comment{Edge: edge, Jobs: []Job{{Workflow: "ci", Name: "test", State: Waiting, Lease: "lease-1"}}})
		if got := strings.Contains(body, "/jobs/lease-1"); got != linked {
			t.Errorf("edge %q: linked %v, want %v:\n%s", edge, got, linked, body)
		}
	}
}

// NO JOBS, NO TABLE, and the line still says so.
func TestABodyWithNoJobsSaysSo(t *testing.T) {
	t.Parallel()

	if got := Render(Comment{}); got != Marker+"\n**billet** ran 0 jobs of this pull request.\n\n" {
		t.Errorf("Render(no jobs) = %q", got)
	}
	if got := Render(Comment{Jobs: []Job{{State: Waiting}}}); !strings.Contains(got, "ran 1 job of this pull request: 1 waiting.") {
		t.Errorf("one job: %q", got)
	}
}
