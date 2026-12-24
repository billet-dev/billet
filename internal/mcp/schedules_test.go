package mcp

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/webauth"
)

// The schedules the tools reach: one of 1001's in bypassPermissions, another of theirs in
// acceptEdits.
var (
	bypassed = strings.Repeat("b", 32)
	accepted = strings.Repeat("c", 32)
)

// schedulesBackend is the API's schedules as the tools reach them, counting what was
// changed and fired.
type schedulesBackend struct {
	mu    sync.Mutex
	rows  map[string]schedule.Schedule
	edits int
	fired int
	// by is the grant the last edit was handed (#1656).
	by schedule.Attribution
}

func newSchedulesBackend() *schedulesBackend {
	now := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	row := func(id string, mode schedule.PermissionMode) schedule.Schedule {
		return schedule.Schedule{ID: id, Owner: "p1001", OwnerID: 1001, Organisation: "acme", Repository: "acme/web",
			Name: "s" + id[:1], Prompt: "Fix it.", Agent: schedule.AgentClaudeCode, PermissionMode: mode,
			TimeLimit: time.Hour, End: schedule.EndDestroy, Timezone: "UTC", CreatedAt: now, NextSlot: now,
			Rule: schedule.Rule{Interval: 1, Unit: schedule.UnitDay, Days: schedule.AllDays, At: 9 * 60}}
	}

	return &schedulesBackend{rows: map[string]schedule.Schedule{
		bypassed: row(bypassed, schedule.PermissionBypass), accepted: row(accepted, schedule.PermissionAcceptEdits),
	}}
}

func (b *schedulesBackend) Create(context.Context, api.WorkspaceOwner, api.ScheduleCreate) (schedule.Schedule,
	error,
) {
	return schedule.Schedule{}, alloc.ErrScheduleRefused
}

func (b *schedulesBackend) Schedule(_ context.Context, id string) (schedule.Schedule, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	s, ok := b.rows[id]
	if !ok {
		return schedule.Schedule{}, alloc.ErrScheduleNotFound
	}

	return s, nil
}

func (b *schedulesBackend) SchedulesOf(context.Context, int64, bool) ([]schedule.Schedule, error) {
	return nil, nil
}

func (b *schedulesBackend) Edit(_ context.Context, id string, _ int64, by schedule.Attribution,
	edit func(*schedule.Schedule) error) (
	schedule.Schedule, error,
) {
	b.mu.Lock()
	defer b.mu.Unlock()

	s := b.rows[id]
	if err := edit(&s); err != nil {
		return schedule.Schedule{}, err
	}

	b.rows[id], b.edits, b.by = s, b.edits+1, by

	return s, nil
}

func (b *schedulesBackend) RunNow(_ context.Context, id string, _ schedule.Attribution, guard func(schedule.Schedule) error) (schedule.Run,
	error,
) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if guard != nil {
		if err := guard(b.rows[id]); err != nil {
			return schedule.Run{}, err
		}
	}

	b.fired++

	return schedule.Run{ID: strings.Repeat("d", 32), ScheduleID: id, Manual: true, State: schedule.RunFiring}, nil
}

func (b *schedulesBackend) Runs(context.Context, string, int) ([]schedule.Run, error) {
	return nil, nil
}

func (b *schedulesBackend) Run(context.Context, string) (schedule.Run, error) {
	return schedule.Run{}, alloc.ErrScheduleRunNotFound
}

func (b *schedulesBackend) Timezone() string { return "UTC" }

func (*schedulesBackend) NoSealingKey(context.Context) bool { return false }

func (*schedulesBackend) Held(context.Context, *schedule.Schedule) []string { return nil }

func (*schedulesBackend) GoldenTooOld(context.Context, *schedule.Schedule) bool {
	return false
}

// WHAT A bypassPermissions SCHEDULE ASKS IS SET ONLY BY ITS OWNER'S OWN HAND (#1321): through
// MCP it is never changed but to pause it or move it to another mode, and never fired; a
// schedule in another mode is changed and fired as asked.
func TestMCPNeverChangesOrFiresABypassSchedule(t *testing.T) {
	t.Parallel()

	b := newSchedulesBackend()
	srv := edge(t, Handler(api.NewWorkspaceOps(newBackend()), api.NewScheduleOps(b, time.Now), "test"),
		grants{"me": token(t, "1001")})
	cs := session(t, srv, "me", "", nil)

	for name, c := range map[string]struct {
		tool    string
		args    map[string]any
		refused bool
	}{
		"a bypass schedule's prompt": {"update_schedule", map[string]any{"id": bypassed,
			"edit": map[string]any{"prompt": "Do something else."}}, true},
		"a bypass schedule resumed": {"update_schedule", map[string]any{"id": bypassed,
			"edit": map[string]any{"paused": false}}, true},
		"a bypass schedule fired": {"run_schedule_now", map[string]any{"id": bypassed}, true},
		"a bypass schedule paused": {"update_schedule", map[string]any{"id": bypassed,
			"edit": map[string]any{"paused": true}}, false},
		"a bypass schedule moved to acceptEdits": {"update_schedule", map[string]any{"id": bypassed,
			"edit": map[string]any{"permission_mode": "acceptEdits"}}, false},
		"another mode's prompt": {"update_schedule", map[string]any{"id": accepted,
			"edit": map[string]any{"prompt": "Do something else."}}, false},
		"another mode fired": {"run_schedule_now", map[string]any{"id": accepted}, false},
	} {
		b.mu.Lock()
		before := b.edits + b.fired
		b.rows[bypassed] = newSchedulesBackend().rows[bypassed]
		b.rows[accepted] = newSchedulesBackend().rows[accepted]
		b.mu.Unlock()

		res := call(t, cs, c.tool, c.args)

		b.mu.Lock()
		acted := b.edits+b.fired != before
		b.mu.Unlock()

		if refused := res.IsError && strings.Contains(textOf(res), "never through MCP"); refused != c.refused ||
			acted == c.refused {
			t.Errorf("%s: %s answered %q (error %t), acted %t; want refused %t", name, c.tool, textOf(res),
				res.IsError, acted, c.refused)
		}
	}
}

// AN MCP CHANGE IS RECORDED AS ITS CONNECTOR'S, NEVER ITS OWNER'S OWN HAND (#1656): the grant the
// tool's token is, handed to the backend that records it.
func TestAnMCPChangeIsRecordedAsItsConnectors(t *testing.T) {
	t.Parallel()

	const connector = "billet-client.eyJuIjoiQ2xhdWRlIn0"

	g := webauth.NewTokenGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "p1001", SubjectID: "1001", TokenID: strings.Repeat("a", 32), TokenClient: connector},
		"https://billet.example.com/mcp", []string{webauth.ScopeWorkspaces}, time.Now().Add(time.Hour))
	t.Cleanup(g.End)

	b := newSchedulesBackend()
	srv := edge(t, Handler(api.NewWorkspaceOps(newBackend()), api.NewScheduleOps(b, time.Now), "test"),
		grants{"me": g})
	cs := session(t, srv, "me", "", nil)

	if res := call(t, cs, "update_schedule", map[string]any{"id": accepted,
		"edit": map[string]any{"time_limit": "2h"}}); res.IsError {
		t.Fatalf("update_schedule answered %q", textOf(res))
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	// AND THE TOKEN IT CAME FROM, whose revocation pauses what it changed (#1421).
	if b.by != (schedule.Attribution{Client: connector, Credential: schedule.TokenCredential(strings.Repeat("a", 32))}) {
		t.Errorf("an MCP change handed the backend %+v; want the token's grant, not its owner's own hand", b.by)
	}
}
