package server

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// A RENAMED TIER'S COMPLETION IS NAMED AT THE START with what an operator can do about its lease, once,
// and one that is settled or served is not.
func TestAStartNamesTheCompletionsNoTierServes(t *testing.T) {
	t.Parallel()

	db := openState(t)
	for _, c := range []state.PendingCompletion{
		{Tier: "old", RequestID: 1, Result: "Succeeded", MessageID: 1, LeaseID: "lease-old", LeaseEpoch: 1,
			LeaseNode: "host-1", Outcome: "done"},
		{Tier: "old", RequestID: 2, Result: "Succeeded", MessageID: 2, LeaseID: "lease-settled", LeaseEpoch: 1,
			Outcome: "done"},
		{Tier: "kept", RequestID: 3, Result: "Succeeded", MessageID: 3, LeaseID: "lease-kept", LeaseEpoch: 1,
			Outcome: "done"},
	} {
		if _, err := db.PutPendingCompletion(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.RetirePendingCompletion(t.Context(), "old", 2, "lease-settled"); err != nil {
		t.Fatal(err)
	}

	var log bytes.Buffer
	s := &Server{completionStore: db, tiers: []config.Tier{{Label: "kept"}},
		log: slog.New(slog.NewTextHandler(&log, nil))}
	s.sayUnservedCompletions(t.Context())
	said := log.String()

	// AND ITS RUN SAYS IT, with no tier left as well, which is when nothing else would.
	log.Reset()
	s.tiers = nil
	if err := s.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "no tiers configured") {
		t.Fatalf("a start with no tiers answered %v", err)
	}
	for _, lease := range []string{"lease-old", "lease-kept"} {
		if !strings.Contains(log.String(), "lease="+lease) {
			t.Errorf("a start with no tiers does not name %s:\n%s", lease, log.String())
		}
	}

	if got := strings.Count(said, "\n"); got != 1 {
		t.Errorf("%d lines, want one:\n%s", got, said)
	}
	for _, word := range []string{"tier=old", "lease=lease-old", "node=host-1", "billet leases release <lease> --force"} {
		if !strings.Contains(said, word) {
			t.Errorf("the line does not say %q:\n%s", word, said)
		}
	}
}

// WHAT COULD NOT BE READ IS SAID, never taken for nothing owed.
func TestAStartSaysItCouldNotReadWhatIsOwed(t *testing.T) {
	t.Parallel()

	db := openState(t)
	if err := execAll(db, `ALTER TABLE pending_completions RENAME COLUMN job_event TO job_event_away`); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	s := &Server{completionStore: db, log: slog.New(slog.NewTextHandler(&log, nil))}
	s.sayUnservedCompletions(t.Context())
	if !strings.Contains(log.String(), "could not read whether a finished job is still owed") {
		t.Errorf("said %q", log.String())
	}
}
