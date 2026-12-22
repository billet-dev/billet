package api

import (
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
)

// AN ATTEMPT RUNS FROM THE FIRST OF ITS JOBS TO BEGIN, which is not always the first billet
// heard of, while the start it shows stays billet's earliest.
func TestAnAttemptRunsFromItsFirstJobToBegin(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	at := func(seconds int) string {
		return base.Add(time.Duration(seconds) * time.Second).Format(time.RFC3339Nano)
	}
	rows := []alloc.JobSummary{
		{LeaseID: "a", GitHubStartedAt: at(0), StartedAt: at(30), ResultAt: at(60)},
		{LeaseID: "b", GitHubStartedAt: at(10), StartedAt: at(15), ResultAt: at(50)},
		{LeaseID: "another attempt's", GitHubStartedAt: at(-90), StartedAt: at(-80), ResultAt: at(99)},
	}
	started, ran := attemptSpan(rows, RunAttempt{Jobs: []JobSummary{{Lease: "a"}, {Lease: "b"}}})
	if started != at(15) || ran == nil || *ran != 60_000 {
		t.Errorf("the attempt started at %s and ran %v ms, want %s and 60000", started, ran, at(15))
	}

	rows[1].StartedAt = ""
	if _, ran := attemptSpan(rows, RunAttempt{Jobs: []JobSummary{{Lease: "a"}, {Lease: "b"}}}); ran != nil {
		t.Errorf("an attempt with a job billet never heard begin ran %d ms, want no length", *ran)
	}
}
