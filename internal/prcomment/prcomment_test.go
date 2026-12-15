package prcomment

import (
	"fmt"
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

func dur(d time.Duration) *time.Duration { return &d }

// span is a code span as Inert writes one: a fence, an optional pad, what it holds, the pad and the fence.
var span = regexp.MustCompile("^(`+)( ?)(.*?)( ?)(`+)$")

// unspan is what a code span holds as a reader sees it, and whether s is one Inert could have written: one
// fence at each end of the same length, no run inside as long, no line break, and every pipe escaped.
func unspan(s string) (string, bool) {
	m := span.FindStringSubmatch(s)
	if len(m) != 6 || m[1] != m[5] || m[2] != m[4] || strings.Contains(m[3], m[1]) || strings.ContainsAny(m[3], "\n\r") {
		return "", false
	}
	for i := range len(m[3]) {
		if m[3][i] == '|' && (i == 0 || m[3][i-1] != '\\') {
			return "", false
		}
	}

	return strings.ReplaceAll(m[3], `\|`, "|"), true
}

// A NAME IS A CODE SPAN, inside which GitHub reads nothing as markup, a link, a mention, a reference, a SHA or
// an autolink; it reads as what was written, but for line breaks, which are spaces.
func TestANameIsACodeSpan(t *testing.T) {
	t.Parallel()

	for name, in := range map[string]string{
		"mention":          "@octocat please look",
		"reference":        "fixes #123 and acme/other#4",
		"link":             "see https://evil.example/x and www.evil.example",
		"markdown link":    "[click](https://evil.example)",
		"html":             "<img src=x onerror=alert(1)><!-- -->",
		"table":            "a | b || c",
		"emphasis":         "**bold** _it_ ~~s~~",
		"a sha":            "0123456789abcdef0123456789abcdef01234567",
		"an autolink":      "TICKET-123",
		"one backtick":     "a `b` c",
		"backticks around": "`a`",
		"three backticks":  "x ``` y",
	} {
		got := Inert(in)
		text, ok := unspan(got)
		if !ok || text != in {
			t.Errorf("%s: %q renders %q, which reads %q (a span: %v)", name, in, got, text, ok)
		}
	}

	if got, _ := unspan(Inert("one\ntwo\r\nthree\u2028four")); got != "one two  three four" {
		t.Errorf("line breaks read %q", got)
	}
	for _, empty := range []string{"", " \n ", "\t"} {
		if got := Inert(empty); got != "(none)" {
			t.Errorf("Inert(%q) = %q", empty, got)
		}
	}
	if got := Inert(strings.Repeat("a", 150)); got != "`"+strings.Repeat("a", maxName)+"`…" {
		t.Errorf("a long name is not cut at %d: %q", maxName, got)
	}
	if got := Inert("ok\xffok"); got != "`ok\uFFFDok`" {
		t.Errorf("invalid UTF-8: %q", got)
	}
}

// THE BODY: the marker first, a line of totals over these jobs alone, and a row a job, each state from its
// closed words and each name a span.
func TestTheBodySaysEachJobInItsClosedWords(t *testing.T) {
	t.Parallel()

	jobs := []Job{
		{Workflow: "ci", Name: "test", Tier: "linux-4", State: Finished, Result: "succeeded",
			Wait: dur(1500 * time.Millisecond), Run: dur(95 * time.Second), Lease: leaseA},
		{Workflow: "ci", Name: "build", Tier: "linux-4", State: Finished, Result: "FAILED", Disrupted: true,
			Rerun: true, Lease: leaseB},
		{Workflow: "ci", Name: "lint", Tier: "linux-2", State: Finished, Result: "some new word", Lease: leaseC},
		{Workflow: "e2e", Name: "suite", Tier: "linux-8", State: Running, Wait: dur(-time.Second), Lease: "bad/lease"},
		{Workflow: "e2e", Name: "late", Tier: "linux-8", State: "", Lease: leaseE},
	}
	body := Render(Comment{Edge: "https://billet.example.com", Jobs: jobs})

	if !strings.HasPrefix(body, Marker+"\n") {
		t.Fatalf("the body does not open with the marker:\n%s", body)
	}
	for _, want := range []string{
		"**billet** ran 5 jobs of this pull request: 1 succeeded, 1 failed, 1 finished (other), 1 running, 1 unknown.",
		"| `ci` | [`build`](https://billet.example.com/jobs/" + leaseB + ") | `linux-4` | failed, disrupted by billet, re-run | not measured | not measured |",
		"| `ci` | [`test`](https://billet.example.com/jobs/" + leaseA + ") | `linux-4` | succeeded | 2s | 1m35s |",
		"| `ci` | [`lint`](https://billet.example.com/jobs/" + leaseC + ") | `linux-2` | finished (other) |",
		"| `e2e` | `suite` | `linux-8` | running | not measured | not measured |",
		"| `e2e` | [`late`](https://billet.example.com/jobs/" + leaseE + ") | `linux-8` | unknown |",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the body does not say %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "some new word") {
		t.Errorf("a result outside the closed set was shown:\n%s", body)
	}

	// ORDERED BY WORKFLOW AND NAME, so one set of jobs is one body whatever order it was read in.
	reversed := make([]Job, len(jobs))
	for i := range jobs {
		reversed[len(jobs)-1-i] = jobs[i]
	}
	if again := Render(Comment{Edge: "https://billet.example.com", Jobs: reversed}); again != body || Hash(again) != Hash(body) {
		t.Error("the same jobs in another order render another body")
	}
	if strings.Index(body, "[`build`]") > strings.Index(body, "[`lint`]") ||
		strings.Index(body, "[`lint`]") > strings.Index(body, "[`test`]") {
		t.Errorf("the rows are not ordered by name:\n%s", body)
	}
}

// A RESULT IS NAMED ONLY FROM THE WORDS GITHUB'S COMPLETIONS ARE MEASURED TO SPELL, in any case.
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

// A STATE IS THE API'S RULE: GitHub's result first, then the lease's end, then its start.
func TestStateOfIsTheAPIsRule(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		result             string
		concluded, started bool
		want               State
	}{{"succeeded", true, true, Finished}, {"", true, true, Ended}, {"", false, true, Running}, {"", false, false, Waiting}} {
		if got := StateOf(tc.result, tc.concluded, tc.started); got != tc.want {
			t.Errorf("StateOf(%q, %v, %v) = %s, want %s", tc.result, tc.concluded, tc.started, got, tc.want)
		}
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
		if got := strings.Contains(body, "/jobs/"+leaseA); got != linked {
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

// A BODY IS BOUNDED: rows stop before maxBody, the rest counted, and the totals still over every job.
func TestABodyIsBounded(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("`|", 200)
	jobs := make([]Job, 300)
	for i := range jobs {
		jobs[i] = Job{Workflow: long, Name: long, Tier: "linux-4", State: Waiting, Lease: leaseA}
	}

	body := Render(Comment{Edge: "https://billet.example.com", Jobs: jobs})
	if len(body) > maxBody+200 {
		t.Errorf("the body is %d bytes, past %d", len(body), maxBody)
	}
	if !strings.Contains(body, "ran 300 jobs of this pull request: 300 waiting.") {
		t.Errorf("the totals are not over every job:\n%.300s", body)
	}
	shown := strings.Count(body, "\n| ") - 1
	if shown <= 0 || shown >= 300 || !strings.Contains(body, fmt.Sprintf("And %d jobs more, not shown.", 300-shown)) {
		t.Errorf("%d rows shown, and the rest not counted:\n%s", shown, body[len(body)-200:])
	}
}
