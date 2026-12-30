package state

import (
	"slices"
	"testing"
)

func TestPendingCompletionsAreDurableAndScopedByTier(t *testing.T) {
	db := open(t)
	ctx := t.Context()
	first := PendingCompletion{
		Tier: "linux", RequestID: 17, RunID: 31, Result: "Succeeded",
		LeaseID: "lease-17", LeaseEpoch: 4, Outcome: "done", ReleaseOnly: true,
	}
	other := PendingCompletion{Tier: "macos", RequestID: 17, RunID: 32, Result: "Failed",
		LeaseID: "lease-18", Outcome: "done"}
	for _, completion := range []PendingCompletion{first, other} {
		if _, err := db.PutPendingCompletion(ctx, completion); err != nil {
			t.Fatalf("PutPendingCompletion(%+v): %v", completion, err)
		}
	}

	got, err := db.PendingCompletions(ctx, "linux")
	if err != nil {
		t.Fatalf("PendingCompletions: %v", err)
	}
	if !slices.Equal(got, []PendingCompletion{first}) {
		t.Fatalf("linux pending completions = %+v, want %+v", got, first)
	}
	if err := db.AcknowledgePendingCompletion(ctx, "linux", first.RequestID, first.LeaseID); err != nil {
		t.Fatalf("AcknowledgePendingCompletion: %v", err)
	}
	if _, err := db.RetirePendingCompletion(ctx, "linux", first.RequestID, first.LeaseID); err != nil {
		t.Fatalf("RetirePendingCompletion: %v", err)
	}
	got, err = db.PendingCompletions(ctx, "linux")
	if err != nil {
		t.Fatalf("PendingCompletions after delete: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("deleted pending completions = %+v", got)
	}
}

func TestPendingCompletionRejectsAnUnusableIdentityOrResult(t *testing.T) {
	db := open(t)
	good := PendingCompletion{Tier: "linux", RequestID: 1, Result: "Succeeded", LeaseID: "lease-1", Outcome: "done"}
	for name, change := range map[string]func(*PendingCompletion){
		"no tier":                    func(c *PendingCompletion) { c.Tier = "" },
		"no request":                 func(c *PendingCompletion) { c.RequestID = 0 },
		"neither result nor message": func(c *PendingCompletion) { c.Result = " " },
		"a negative run":             func(c *PendingCompletion) { c.RunID = -1 },
		"a negative message":         func(c *PendingCompletion) { c.MessageID = -1 },
		"a negative epoch":           func(c *PendingCompletion) { c.LeaseEpoch = -1 },
		"a blank node":               func(c *PendingCompletion) { c.LeaseNode = " " },
		"no lease":                   func(c *PendingCompletion) { c.LeaseID = "" },
		"a blank lease":              func(c *PendingCompletion) { c.LeaseID = " " },
		"no outcome":                 func(c *PendingCompletion) { c.Outcome = "" },
		"an unknown outcome":         func(c *PendingCompletion) { c.Outcome = "lost" },
	} {
		bad := good
		change(&bad)
		if _, err := db.PutPendingCompletion(t.Context(), bad); err == nil {
			t.Errorf("%s: PutPendingCompletion accepted %+v", name, bad)
		}
	}
	if _, err := db.PutPendingCompletion(t.Context(), good); err != nil {
		t.Errorf("the one they are made from is refused too: %v", err)
	}
}

// A LEASE RUNS ONE JOB, so its completion told again never takes back a step of its settlement,
// whichever message brought it.
func TestACompletionToldAgainTakesNothingBack(t *testing.T) {
	db := open(t)
	ctx := t.Context()
	completion := PendingCompletion{
		Tier: "linux", RequestID: 19, RunID: 41, Result: "Succeeded", MessageID: 10,
		LeaseID: "lease-19", LeaseEpoch: 3, LeaseNode: "holder", Outcome: "failed", ReleaseOnly: true,
	}
	put := func(c PendingCompletion, want PendingCompletionDisposition) {
		t.Helper()

		if got, err := db.PutPendingCompletion(ctx, c); err != nil || got != want {
			t.Fatalf("PutPendingCompletion(%+v): %v, %v; want %v", c, got, err, want)
		}
	}
	kept := func() PendingCompletion {
		t.Helper()

		got, err := db.PendingCompletions(ctx, "linux")
		if err != nil || len(got) != 1 {
			t.Fatalf("PendingCompletions: %+v, %v; want one", got, err)
		}

		return got[0]
	}
	put(completion, PendingCompletionActionable)
	if err := db.AcknowledgePendingCompletion(ctx, "linux", 19, "lease-19"); err != nil {
		t.Fatal(err)
	}

	again := completion
	again.ReleaseOnly, again.Outcome, again.LeaseEpoch, again.LeaseNode = false, "done", 0, ""
	for _, message := range []int64{9, 10, 11} {
		again.MessageID, again.Result = message, "Failed"
		put(again, PendingCompletionActionable)
		if got := kept(); !got.ReleaseOnly || got.Outcome != "failed" || got.LeaseEpoch != 3 || got.LeaseNode != "holder" ||
			!got.Acknowledged || got.Result != "Succeeded" {
			t.Errorf("told again by message %d it is %+v", message, got)
		}
	}

	db = open(t)
	put(completion, PendingCompletionActionable)
	if acknowledged, err := db.RetirePendingCompletion(ctx, "linux", 19, "lease-19"); err != nil || acknowledged {
		t.Fatalf("settled: acknowledged %t, %v; GitHub was told nothing", acknowledged, err)
	}
	for _, message := range []int64{9, 10, 11} {
		again.MessageID = message
		put(again, PendingCompletionRetired)
		if got := kept(); !got.Retired || got.MessageID != 10 || got.Result != "Succeeded" {
			t.Errorf("told again by message %d once settled it is %+v", message, got)
		}
	}
}

func TestPendingCompletionDeletionWaitsForSettlementAndAcknowledgement(t *testing.T) {
	db := open(t)
	completion := PendingCompletion{
		Tier: "linux", RequestID: 20, RunID: 43, Result: "Succeeded", MessageID: 12,
		LeaseID: "lease-20", Outcome: "done",
	}
	if _, err := db.PutPendingCompletion(t.Context(), completion); err != nil {
		t.Fatalf("PutPendingCompletion: %v", err)
	}
	if _, err := db.RetirePendingCompletion(t.Context(), "linux", 20, "lease-20"); err != nil {
		t.Fatalf("retire before acknowledgement: %v", err)
	}
	got, err := db.PendingCompletions(t.Context(), "linux")
	if err != nil {
		t.Fatalf("PendingCompletions before acknowledgement: %v", err)
	}
	if len(got) != 1 || !got[0].Retired {
		t.Fatalf("settlement deleted the pre-acknowledgement tombstone: %+v", got)
	}
	if err := db.AcknowledgePendingCompletion(t.Context(), "linux", 20, "lease-20"); err != nil {
		t.Fatalf("acknowledge retired completion: %v", err)
	}
	got, err = db.PendingCompletions(t.Context(), "linux")
	if err != nil {
		t.Fatalf("PendingCompletions after acknowledgement: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("settled and acknowledged completion remained: %+v", got)
	}
}

// WHAT THE COMPLETION SAID ABOUT ITS JOB SURVIVES WITH IT, every field read
// back, because a restored completion is compared against the binding and a
// field that did not round-trip would make every restored completion either
// unprovable or, worse, equal to an empty binding.
func TestAPendingCompletionKeepsItsJobIdentity(t *testing.T) {
	db := open(t)
	ctx := t.Context()
	completion := PendingCompletion{
		Tier: "linux", RequestID: 18, RunID: 33, Result: "succeeded", MessageID: 4,
		LeaseID: "lease-18", Outcome: "done",
		JobID: "job-18", JobOwner: "acme", JobRepository: "api",
		JobWorkflowRef: "acme/api/.github/workflows/ci.yml@refs/heads/main", JobEvent: "push",
	}
	if _, err := db.PutPendingCompletion(ctx, completion); err != nil {
		t.Fatalf("PutPendingCompletion: %v", err)
	}

	got, err := db.PendingCompletions(ctx, "linux")
	if err != nil {
		t.Fatalf("PendingCompletions: %v", err)
	}
	if !slices.Equal(got, []PendingCompletion{completion}) {
		t.Fatalf("pending completions = %+v, want %+v", got, completion)
	}
}

// A COMPLETION TOLD AGAIN CANNOT ERASE OR REPLACE THE IDENTITY FIRST RECORDED, whether it carries none
// or another, because that identity is the completion's own evidence after a restart.
func TestARedeliveredCompletionKeepsTheIdentityItFirstRecorded(t *testing.T) {
	db := open(t)
	ctx := t.Context()
	first := PendingCompletion{
		Tier: "linux", RequestID: 19, RunID: 34, Result: "succeeded", MessageID: 5,
		LeaseID: "lease-19", LeaseEpoch: 2, Outcome: "done", ReleaseOnly: true,
		JobID: "job-19", JobOwner: "acme", JobRepository: "api",
		JobWorkflowRef: "acme/api/.github/workflows/ci.yml@refs/heads/main", JobEvent: "push",
	}
	if _, err := db.PutPendingCompletion(ctx, first); err != nil {
		t.Fatalf("PutPendingCompletion: %v", err)
	}

	empty := first
	empty.JobID, empty.JobOwner, empty.JobRepository, empty.JobWorkflowRef, empty.JobEvent =
		"", "", "", "", ""
	other := first
	other.JobID, other.JobEvent = "job-20", "workflow_dispatch"
	for _, redelivery := range []PendingCompletion{empty, other} {
		if _, err := db.PutPendingCompletion(ctx, redelivery); err != nil {
			t.Fatalf("redelivered PutPendingCompletion: %v", err)
		}
		got, err := db.PendingCompletions(ctx, "linux")
		if err != nil {
			t.Fatalf("PendingCompletions: %v", err)
		}
		if len(got) != 1 || got[0].JobID != first.JobID || got[0].JobEvent != first.JobEvent ||
			got[0].JobWorkflowRef != first.JobWorkflowRef {
			t.Fatalf("after a redelivery carrying %q, identity = %+v, want the first", redelivery.JobID, got)
		}
	}
}
