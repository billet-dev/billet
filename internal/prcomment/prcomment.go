// Package prcomment is the comment billet writes on a pull request saying how that pull
// request's own jobs ran on billet (#519): what it holds, the one rendering of its body,
// and the marker it is found again by. A leaf of the standard library.
//
// WHAT IT NEVER HOLDS: anything a job wrote (a log line, a step or a test's name), any
// host or node, and any figure over more than the pull request's own jobs. Which jobs
// are its pull request's own is decided where they are read, by GitHub's ids; this
// package renders what it is handed and nothing else.
//
// EVERY NAME GITHUB GAVE IS INERT TEXT. A workflow's or a job's name is chosen by
// whoever wrote the workflow, so it is rendered with every character outside a small
// safe set as a numeric character reference, which no Markdown or HTML is made of. AND
// A REFERENCE ALONE IS NOT ENOUGH: a reference is resolved to its character before
// GitHub finds mentions, issue references and bare links in the text, so each of '@',
// '#', ':', '.' and '/' is followed by a zero-width space, which no mention, reference
// or link runs across. Not yet measured on GitHub's renderer (#519).
package prcomment

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Marker opens every body this package renders, so a comment billet created and lost
// the record of is found again among those its App wrote, never by its words.
const Marker = "<!-- billet:pull-request-comment v1 -->"

// State is where a job is, in the API's words.
type State string

// The states, as the API words them (internal/api's jobStateOf).
const (
	Waiting  State = "waiting"
	Running  State = "running"
	Finished State = "finished"
	Ended    State = "ended"
)

// StateOf is where a job is, by internal/api's rule (jobStateOf), which a test there holds this to: GitHub's
// result first, then its lease's end, then its start.
func StateOf(result string, concluded, started bool) State {
	switch {
	case result != "":
		return Finished
	case concluded:
		return Ended
	case started:
		return Running
	default:
		return Waiting
	}
}

// Job is one of the pull request's own jobs, as its comment shows it.
type Job struct {
	// Workflow and Name are the workflow's and the job's names as GitHub gave them.
	Workflow, Name string
	// Tier is billet's tier the job ran on, a label billet's config holds to its grammar.
	Tier  string
	State State
	// Result is GitHub's word for a finished job's result, shown only from a closed set.
	Result string
	// Wait and Run are how long it waited and ran, by the API's rules; nil when not measured.
	Wait, Run *time.Duration
	// Disrupted says billet disrupted it; Rerun that it is a later attempt of its run.
	Disrupted, Rerun bool
	// Lease is billet's id for the job, which names its page in the app.
	Lease string
}

// Comment is one pull request's comment.
type Comment struct {
	Jobs []Job
	// Edge is the deployment's edge, as https://host, where each job's page is linked;
	// empty for a deployment that serves none.
	Edge string
}

// results is GitHub's results a comment shows by name, as its completions spell them in any case
// (internal/alloc's ResultSucceeded, internal/server's resultFailed and resultCanceled); any other is
// shown as "finished (other)", never as one of these.
var results = map[string]string{
	"succeeded": "succeeded",
	"failed":    "failed",
	"canceled":  "cancelled",
}

// maxBody is the most bytes a body's rows may take, under GitHub's limit on a comment's size (65,536
// characters, not yet measured, #519); the rows past it are counted, not shown.
const maxBody = 60_000

// breakAfter is the characters a mention, an issue reference or a link is made across,
// each followed by zeroWidthSpace.
const breakAfter = "@#:./"

// zeroWidthSpace is U+200B as a reference.
const zeroWidthSpace = "&#8203;"

// maxName is how many characters of a name are shown.
const maxName = 100

// Render is the comment's body: the marker, a line of totals, and a table of the jobs
// by workflow and name. Two comments holding the same jobs render the same bytes.
func Render(c Comment) string {
	jobs := append([]Job(nil), c.Jobs...)
	sort.SliceStable(jobs, func(i, j int) bool {
		if jobs[i].Workflow != jobs[j].Workflow {
			return jobs[i].Workflow < jobs[j].Workflow
		}
		if jobs[i].Name != jobs[j].Name {
			return jobs[i].Name < jobs[j].Name
		}

		return jobs[i].Lease < jobs[j].Lease
	})

	var b strings.Builder
	b.WriteString(Marker + "\n")
	b.WriteString("**billet** ran " + count(len(jobs), "job") + " of this pull request")
	if t := totals(jobs); t != "" {
		b.WriteString(": " + t)
	}
	b.WriteString(".\n\n")

	if len(jobs) == 0 {
		return b.String()
	}

	b.WriteString("| Workflow | Job | Tier | State | Waited | Ran |\n|---|---|---|---|---|---|\n")
	// BOUNDED: a row a name of a hundred references can take kilobytes, so the rows stop at maxBody
	// and the rest are counted.
	for i := range jobs {
		j := &jobs[i]
		name := Inert(j.Name)
		if link := jobLink(c.Edge, j.Lease); link != "" {
			name = "[" + name + "](" + link + ")"
		}
		row := fmt.Sprintf("| %s | %s | %s | %s | %s | %s |\n", Inert(j.Workflow), name, Inert(j.Tier), state(j),
			duration(j.Wait), duration(j.Run))
		if b.Len()+len(row) > maxBody {
			fmt.Fprintf(&b, "\nAnd %s more, not shown.\n", count(len(jobs)-i, "job"))

			break
		}
		b.WriteString(row)
	}

	return b.String()
}

// Hash is a body's digest, which the ledger keeps so a body is written only once it changed.
func Hash(body string) string {
	sum := sha256.Sum256([]byte(body))

	return hex.EncodeToString(sum[:])
}

// state is how a job's state reads, its result named only from the closed set, and its
// disruption and re-run said.
func state(j *Job) string {
	s := string(j.State)
	switch j.State {
	case Waiting, Running, Ended:
	case Finished:
		if r, ok := results[strings.ToLower(j.Result)]; ok {
			s = r
		} else {
			s = "finished (other)"
		}
	default:
		s = "unknown"
	}
	if j.Disrupted {
		s += ", disrupted by billet"
	}
	if j.Rerun {
		s += ", re-run"
	}

	return s
}

// totals is the line's count of each state, in a fixed order, and nothing over more than
// these jobs.
func totals(jobs []Job) string {
	counts := map[string]int{}
	for i := range jobs {
		s := state(&Job{State: jobs[i].State, Result: jobs[i].Result})
		counts[s]++
	}
	var parts []string
	for _, s := range []string{"succeeded", "failed", "cancelled", "finished (other)", "running",
		"waiting", "ended", "unknown"} {
		if n := counts[s]; n > 0 {
			parts = append(parts, strconv.Itoa(n)+" "+s)
		}
	}

	return strings.Join(parts, ", ")
}

// duration is a measured duration to the second, or "not measured".
func duration(d *time.Duration) string {
	if d == nil || *d < 0 {
		return "not measured"
	}

	return d.Round(time.Second).String()
}

// count is n things, said in the singular for one.
func count(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}

	return strconv.Itoa(n) + " " + thing + "s"
}

// jobLink is a job's page on the edge, or nothing for an edge that is not an https
// origin or a lease that is not billet's id.
func jobLink(edge, lease string) string {
	if !strings.HasPrefix(edge, "https://") || strings.ContainsAny(edge[len("https://"):], "/?#@ \t\r\n\"'<>()[]") ||
		len(edge) == len("https://") || !leaseID(lease) {
		return ""
	}

	return edge + "/jobs/" + lease
}

// leaseID reports whether s is shaped as billet's lease ids are: letters, digits and dashes.
func leaseID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}

	return true
}

// Inert is s as text nothing reads as markup: at most maxName characters, every control
// and line break a space, every character but an ASCII letter or digit, a space, '-', ','
// or a parenthesis written as a numeric character reference, and each of "@#:./"
// followed by a zero-width space. An empty name reads "(none)".
func Inert(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n == maxName {
			b.WriteString("&#8230;")

			break
		}
		n++
		switch {
		case unicode.IsControl(r) || r == ' ' || r == ' ':
			b.WriteByte(' ')
		case r < utf8.RuneSelf && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			strings.ContainsRune(" -,()", r)):
			b.WriteRune(r)
		default:
			fmt.Fprintf(&b, "&#%d;", r)
			if strings.ContainsRune(breakAfter, r) {
				b.WriteString(zeroWidthSpace)
			}
		}
	}
	if strings.TrimSpace(b.String()) == "" {
		return "(none)"
	}

	return b.String()
}
