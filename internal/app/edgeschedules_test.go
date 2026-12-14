package app

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// cliHand is billet's own command line, its person's own hand, as a schedule records the grant
// that made or changed it (#1656).
var cliHand = schedule.Attribution{Client: "billet-cli", OwnHand: true}

// A RULE WRITTEN AGAIN IS READ IN THE DEPLOYMENT'S TIMEZONE NOW (#1321): an edit of its rule
// records the zone server.workspaces.schedules names now, and an edit that leaves the rule
// keeps the zone it was written in.
func TestAnEditedRuleIsReadInTheDeploymentsTimezoneNow(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	db, err := state.Open(ctx, ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 32 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	s, err := a.CreateSchedule(ctx, alloc.ScheduleRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, Repository: "acme/test",
		RepositoryID: 7777, Name: "nightly", Prompt: "Fix the flaky test.", Agent: schedule.AgentClaudeCode,
		PermissionMode: schedule.PermissionDefault, TimeLimit: time.Hour, End: schedule.EndDestroy,
		Rule:     schedule.Rule{Interval: 1, Unit: schedule.UnitDay, Days: schedule.AllDays, At: 9 * 60},
		Timezone: "UTC", CreatedBy: "octocat", By: cliHand,
	}, schedule.Quotas{Schedules: 10, ConcurrentRuns: 2, RunsPerDay: 24})
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	e := &edgeSchedules{a: a, settings: config.ScheduleSettings{Timezone: "Europe/London"}}

	kept, err := e.Edit(ctx, s.ID, s.Epoch, cliHand, func(s *schedule.Schedule) error {
		s.Prompt = "Fix every flaky test."

		return nil
	})
	if err != nil || kept.Timezone != "UTC" {
		t.Fatalf("an edit of the prompt alone left the zone %q (%v), want the one it was written in", kept.Timezone,
			err)
	}

	moved, err := e.Edit(ctx, s.ID, kept.Epoch, cliHand, func(s *schedule.Schedule) error {
		s.Rule.At = 10 * 60

		return nil
	})
	if err != nil || moved.Timezone != "Europe/London" {
		t.Errorf("an edit of the rule recorded the zone %q (%v), want the deployment's now", moved.Timezone, err)
	}

	// A ZONE THAT NO LONGER LOADS (#1424), which billet paused the schedule for: its owner's save of
	// anything takes the deployment's zone, so it resumes.
	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspace_schedules SET timezone = 'Nowhere/Nothing' WHERE id = $1`,
			s.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	unloaded, err := a.Schedule(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}

	resaved, err := e.Edit(ctx, s.ID, unloaded.Epoch, cliHand, func(s *schedule.Schedule) error {
		s.Prompt = "Fix the flaky test again."

		return nil
	})
	if err != nil || resaved.Timezone != "Europe/London" {
		t.Errorf("a save of a schedule whose zone no longer loads recorded %q (%v), want the deployment's",
			resaved.Timezone, err)
	}
}

// A SCHEDULE THE API ASKS PAUSED IS RECORDED PAUSED BY THE LEDGER (#1321): what a schedule in auto
// that MCP makes is, awaiting its owner's confirmation, never one that fires its next slot.
func TestAScheduleAskedPausedIsRecordedPaused(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	db, err := state.Open(ctx, ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 32 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	req, err := workspacectl.NewRequests(a, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
		workspacectl.WithWriteAccess(grantedAccess{}))
	if err != nil {
		t.Fatal(err)
	}

	e := &edgeSchedules{a: a, req: req, settings: config.ScheduleSettings{Timezone: "UTC", MaxPerOwner: 10,
		ConcurrentRuns: 2, RunsPerDay: 24}}

	// EACH BY THE GRANT ITS CALLER HANDED, which the ledger records as what made it (#1656).
	by := map[bool]schedule.Attribution{
		true:  {Client: "billet-client.eyJuIjoiQ2xhdWRlIn0", OwnHand: false},
		false: {Client: "billet-cli", OwnHand: true},
	}

	for name, paused := range map[string]bool{"asked-paused": true, "not-asked": false} {
		s, err := e.Create(ctx, api.WorkspaceOwner{ID: provedOctocat.User, Login: "octocat"}, api.ScheduleCreate{
			Name: name, Repository: "acme/test", Prompt: "Fix it.", Agent: schedule.AgentClaudeCode,
			PermissionMode: schedule.PermissionAuto, TimeLimit: time.Hour, End: schedule.EndDestroy,
			Rule:   schedule.Rule{Interval: 1, Unit: schedule.UnitDay, Days: schedule.AllDays, At: 9 * 60},
			Paused: paused, By: by[paused],
		})
		if err != nil {
			t.Fatalf("%s: Create: %v", name, err)
		}

		got, err := a.Schedule(ctx, s.ID)
		if err != nil || got.Paused() != paused {
			t.Errorf("%s: the ledger holds the schedule paused %t (%v), want %t", name, got.Paused(), err, paused)
		}

		if got.MadeBy != by[paused] || got.ChangedBy != by[paused] {
			t.Errorf("%s: the ledger records it made by %+v and changed by %+v; want %+v for both", name,
				got.MadeBy, got.ChangedBy, by[paused])
		}
	}
}

// A RUN ASKED NOW CARRIES ITS CALLER'S GRANT TO THE LEDGER (#1421): the edge's backend hands the
// allocator the credential, so a session that has ended asks no run, while one that stands does.
func TestARunNowCarriesItsCallersGrant(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	db, err := state.Open(ctx, ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 32 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	s, err := a.CreateSchedule(ctx, alloc.ScheduleRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, Repository: "acme/test",
		RepositoryID: 7777, Name: "nightly", Prompt: "Fix the flaky test.", Agent: schedule.AgentClaudeCode,
		PermissionMode: schedule.PermissionAcceptEdits, TimeLimit: time.Hour, End: schedule.EndDestroy,
		Rule:     schedule.Rule{Interval: 1, Unit: schedule.UnitDay, Days: schedule.AllDays, At: 9 * 60},
		Timezone: "UTC", CreatedBy: "octocat", By: cliHand,
	}, schedule.Quotas{Schedules: 10, ConcurrentRuns: 2, RunsPerDay: 24})
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	const ended = "70000000000000000000000000000001"

	now := time.Now()
	if err := a.CreateEdgeSession(ctx, alloc.NewEdgeSession{ID: ended, TokenHash: strings.Repeat("a", 64),
		CSRFHash: strings.Repeat("b", 64), Kind: alloc.EdgeSessionGitHub, Issuer: "github", Subject: "octocat",
		SubjectID: "583231", DisplayName: "octocat", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatalf("CreateEdgeSession: %v", err)
	}

	if _, err := a.EndEdgeSession(ctx, ended, alloc.EdgeSignedOut, "octocat"); err != nil {
		t.Fatal(err)
	}

	e := &edgeSchedules{a: a, settings: config.ScheduleSettings{Timezone: "UTC", Grace: 15 * time.Minute}}

	if _, err := e.RunNow(ctx, s.ID, schedule.Attribution{Client: "session", OwnHand: true,
		Credential: schedule.SessionCredential(ended)}, nil); !errors.Is(err, alloc.ErrScheduleRefused) {
		t.Errorf("a run now by a session that ended answered %v, want it refused", err)
	}
}

// A SCHEDULE'S CAP OF SUSPENDED WORKSPACES IS HELD WITHIN ITS OWNER'S WORKSPACE CAP (#1429): a create
// past it is refused before GitHub is asked anything, an edit raising it past it is refused, and one
// within it is saved.
func TestASchedulesSuspendedCapIsHeldWithinTheWorkspaceCap(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	db, err := state.Open(ctx, ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 32 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	e := &edgeSchedules{a: a, settings: config.ScheduleSettings{Timezone: "UTC", Grace: 15 * time.Minute},
		workspaces: 3}

	// NO PROOF IS ASKED OF ONE PAST THE CAP: the backend has no requests to ask it with.
	if _, err := e.Create(ctx, api.WorkspaceOwner{Login: "octocat", ID: 583231}, api.ScheduleCreate{
		Name: "nightly", Repository: "acme/test", MaxSuspended: 4,
	}); !errors.As(err, new(*api.Refusal)) || !strings.Contains(err.Error(), "at most your 3 workspaces") {
		t.Errorf("a create holding 4 suspended under a cap of 3 answered %v, want refused naming the cap", err)
	}

	s, err := a.CreateSchedule(ctx, alloc.ScheduleRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, Repository: "acme/test",
		RepositoryID: 7777, Name: "nightly", Prompt: "Fix the flaky test.", Agent: schedule.AgentClaudeCode,
		PermissionMode: schedule.PermissionAcceptEdits, TimeLimit: time.Hour, End: schedule.EndDestroy,
		Rule:     schedule.Rule{Interval: 1, Unit: schedule.UnitDay, Days: schedule.AllDays, At: 9 * 60},
		Timezone: "UTC", CreatedBy: "octocat", By: cliHand,
	}, schedule.Quotas{Schedules: 10, ConcurrentRuns: 2, RunsPerDay: 24})
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	// ONE NOT NAMED IS THE DEFAULT, OR THE WORKSPACE CAP WHERE THAT IS LESS.
	for workspaces, want := range map[int]int{0: schedule.DefaultMaxSuspended, 1: 1, 3: schedule.DefaultMaxSuspended} {
		got, err := (&edgeSchedules{workspaces: workspaces}).suspendedCap(0)
		if err != nil || got != want {
			t.Errorf("a cap not named under a workspace cap of %d is %d (%v), want %d", workspaces, got, err, want)
		}
	}

	for want, n := range map[bool]int{false: 4, true: 3} {
		got, err := e.Edit(ctx, s.ID, s.Epoch, cliHand, func(s *schedule.Schedule) error {
			s.MaxSuspended = n

			return nil
		})

		switch {
		case want && (err != nil || got.MaxSuspended != n):
			t.Errorf("an edit to %d under a cap of 3 answered %d (%v), want saved", n, got.MaxSuspended, err)
		case !want && !errors.Is(err, alloc.ErrScheduleRefused):
			t.Errorf("an edit to %d under a cap of 3 answered %v, want refused", n, err)
		case want:
			s = got
		}
	}
}

// THE EDGE SAYS A DEPLOYMENT HOLDS NO SEALING KEY ONLY ON THE LEDGER'S WORD (#1459): true with none,
// false once one is made.
func TestTheEdgeSaysAMissingSealingKeyOnTheLedgersWord(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	db, err := state.Open(ctx, ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 32 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	e := &edgeSchedules{a: a}

	if !e.NoSealingKey(ctx) {
		t.Error("a ledger with no sealing key was not said to hold none")
	}

	// A READ THAT FAILS IS COULD-NOT-TELL, never a key said missing.
	gone, cancel := context.WithCancel(ctx)
	cancel()

	if e.NoSealingKey(gone) {
		t.Error("a read that failed said the ledger holds no sealing key")
	}

	sealable(t, a)

	if e.NoSealingKey(ctx) {
		t.Error("a ledger holding a sealing key was said to hold none")
	}
}
