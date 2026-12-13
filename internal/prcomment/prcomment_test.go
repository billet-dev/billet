package prcomment

import (
	"fmt"
	"html"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Lease ids shaped as billet's: 32 lowercase hex (internal/alloc's newLeaseID).
const (
	leaseA = "0123456789abcdef0123456789abcdef"
	leaseB = "1123456789abcdef0123456789abcdef"
	leaseC = "2123456789abcdef0123456789abcdef"
	leaseE = "4123456789abcdef0123456789abcdef"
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
		for _, made := range []string{"[", "]", "<", ">", "|", "*", "`", "~", "\n", "\r", "\\", "&", "\u2028", "!", "#", "@", "_"} {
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
	if got := Inert("build (ubuntu-24, go-1)"); got != "build (ubuntu-24, go-1)" {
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
			Wait: dur(1500 * time.Millisecond), Run: dur(95 * time.Second), Lease: leaseA},
		{Workflow: "ci", Name: "build", Tier: "linux-4", State: Finished, Result: "FAILED", Disrupted: true,
			Rerun: true, Lease: leaseB},
		{Workflow: "ci", Name: "lint", Tier: "linux-2", State: Finished, Result: "some new word", Lease: leaseC},
		{Workflow: "e2e", Name: "suite", Tier: "linux-8", State: Running, Wait: dur(-time.Second), Lease: "bad/lease"},
		{Workflow: "e2e", Name: "late", Tier: "linux-8", State: "", Lease: leaseE},
	}})

	if !strings.HasPrefix(body, Marker+"\n") {
		t.Fatalf("the body does not open with the marker:\n%s", body)
	}
	for _, want := range []string{
		"**billet** ran 5 jobs of this pull request: 1 succeeded, 1 failed, 1 finished (other), 1 running, 1 unknown.",
		"| ci | [build](https://billet.example.com/jobs/" + leaseB + ") | linux-4 | failed, disrupted by billet, re-run | not measured | not measured |",
		"| ci | [test](https://billet.example.com/jobs/" + leaseA + ") | linux-4 | succeeded | 2s | 1m35s |",
		"| ci | [lint](https://billet.example.com/jobs/" + leaseC + ") | linux-2 | finished (other) |",
		"| e2e | suite | linux-8 | running | not measured | not measured |",
		"| e2e | [late](https://billet.example.com/jobs/" + leaseE + ") | linux-8 | unknown |",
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
		{Workflow: "e2e", Name: "late", Tier: "linux-8", State: "", Lease: leaseE},
		{Workflow: "e2e", Name: "suite", Tier: "linux-8", State: Running, Wait: dur(-time.Second), Lease: "bad/lease"},
		{Workflow: "ci", Name: "lint", Tier: "linux-2", State: Finished, Result: "some new word", Lease: leaseC},
		{Workflow: "ci", Name: "build", Tier: "linux-4", State: Finished, Result: "FAILED", Disrupted: true,
			Rerun: true, Lease: leaseB},
		{Workflow: "ci", Name: "test", Tier: "linux-4", State: Finished, Result: "succeeded",
			Wait: dur(1500 * time.Millisecond), Run: dur(95 * time.Second), Lease: leaseA},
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
		body := Render(Comment{Edge: edge, Jobs: []Job{{Workflow: "ci", Name: "test", State: Waiting, Lease: leaseA}}})
		if got := strings.Contains(body, "/jobs/"+leaseA+""); got != linked {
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

// A RESULT IS NAMED ONLY FROM THE WORDS GITHUB'S COMPLETIONS ARE MEASURED TO SPELL, in any case; a guess at
// another spelling is "other", never a name it might not mean.
func TestAResultIsNamedOnlyFromItsMeasuredWords(t *testing.T) {
	t.Parallel()

	for result, want := range map[string]string{
		"succeeded": "succeeded", "Succeeded": "succeeded", "failed": "failed", "FAILED": "failed",
		"canceled": "cancelled", "Canceled": "cancelled",
		"success": "finished (other)", "failure": "finished (other)", "skipped": "finished (other)", "": "finished (other)",
	} {
		if got := state(&Job{State: Finished, Result: result}); got != want {
			t.Errorf("result %q reads %q, want %q", result, got, want)
		}
	}
}

// A BODY IS BOUNDED: rows stop before maxBody, the rest counted, and the totals still over every job.
func TestABodyIsBounded(t *testing.T) {
	t.Parallel()

	hostile := strings.Repeat("@.", 200)
	jobs := make([]Job, 300)
	for i := range jobs {
		jobs[i] = Job{Workflow: hostile, Name: hostile, Tier: "linux-4", State: Waiting, Lease: leaseA}
	}

	body := Render(Comment{Edge: "https://billet.example.com", Jobs: jobs})
	if len(body) > maxBody+200 {
		t.Errorf("the body is %d bytes, past %d", len(body), maxBody)
	}
	if !strings.Contains(body, "ran 300 jobs of this pull request: 300 waiting.") {
		t.Errorf("the totals are not over every job:\n%.300s", body)
	}
	shown := strings.Count(body, "\n| ") - 1
	if shown <= 0 || shown >= 300 || !strings.Contains(body, fmt.Sprintf("And %d jobs more, not shown.", 300-shown)) &&
		!strings.Contains(body, fmt.Sprintf("And %d more, not shown.", 300-shown)) {
		t.Errorf("%d rows shown, and the rest not counted:\n%s", shown, body[len(body)-200:])
	}
}
