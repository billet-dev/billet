package mcp

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/schedule"
)

// consentBackend is the schedules backend that also records what a create asked, answering it
// recorded as asked: paused where it was asked paused.
type consentBackend struct {
	*schedulesBackend
	created []api.ScheduleCreate
}

func (b *consentBackend) Create(_ context.Context, owner api.WorkspaceOwner, c api.ScheduleCreate) (
	schedule.Schedule, error,
) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.created = append(b.created, c)
	now := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)

	s := schedule.Schedule{ID: strings.Repeat("e", 32), OwnerID: owner.ID, Owner: owner.Login, Name: c.Name,
		Repository: c.Repository, Prompt: c.Prompt, Agent: c.Agent, PermissionMode: c.PermissionMode,
		TimeLimit: c.TimeLimit, End: c.End, Rule: c.Rule, Timezone: "UTC", CreatedAt: now, UpdatedAt: now}
	if c.Paused {
		s.PausedAt = now
	}

	return s, nil
}

// A SCHEDULE IN AUTO IS STARTED ONLY BY ITS OWNER'S OWN CONFIRMATION, NEVER THROUGH MCP (#1321): a tool
// call may be an agent's own, reading what someone else wrote, and auto runs commands with nobody
// asked. Made in auto through MCP it is saved paused, saying how its owner confirms it; MCP never
// resumes one, never fires one paused, and a change to what one not paused runs pauses it again.
// One in acceptEdits, whose agent works on the prompt with nobody there too, is held the same
// (#1623): every mode MCP can name waits for the owner.
func TestMCPNeverStartsAScheduleInAutoWithoutItsOwner(t *testing.T) {
	t.Parallel()

	confirmed, unconfirmed, unaccepted := strings.Repeat("f", 32), strings.Repeat("a", 32), strings.Repeat("e", 32)
	rule := map[string]any{"interval": 1, "unit": "week", "days": []string{"monday"}, "at": "09:00"}

	for name, c := range map[string]struct {
		tool    string
		args    map[string]any
		refused bool
		// paused is whether the schedule acted on is paused after the call.
		paused bool
		id     string
	}{
		"created in auto, by default": {"create_schedule", map[string]any{"name": "nightly", "repository": "acme/web",
			"prompt": "Fix it.", "rule": rule}, false, true, ""},
		"created in acceptEdits": {"create_schedule", map[string]any{"name": "nightly", "repository": "acme/web",
			"prompt": "Fix it.", "permission_mode": "acceptEdits", "rule": rule}, false, true, ""},
		"an unconfirmed acceptEdits schedule resumed": {"update_schedule", map[string]any{"id": unaccepted,
			"edit": map[string]any{"paused": false}}, true, true, unaccepted},
		"an unconfirmed acceptEdits schedule fired": {"run_schedule_now", map[string]any{"id": unaccepted}, true, true,
			unaccepted},
		"a confirmed acceptEdits schedule fired": {"run_schedule_now", map[string]any{"id": accepted}, false, false,
			accepted},
		"an unconfirmed auto schedule resumed": {"update_schedule", map[string]any{"id": unconfirmed,
			"edit": map[string]any{"paused": false}}, true, true, unconfirmed},
		"an unconfirmed auto schedule fired": {"run_schedule_now", map[string]any{"id": unconfirmed}, true, true,
			unconfirmed},
		"a confirmed auto schedule fired": {"run_schedule_now", map[string]any{"id": confirmed}, false, false,
			confirmed},
		"a confirmed auto schedule's prompt changed": {"update_schedule", map[string]any{"id": confirmed,
			"edit": map[string]any{"prompt": "Do something else."}}, false, true, confirmed},
		"a confirmed auto schedule paused": {"update_schedule", map[string]any{"id": confirmed,
			"edit": map[string]any{"paused": true}}, false, true, confirmed},
		"a confirmed acceptEdits schedule's time limit changed": {"update_schedule", map[string]any{"id": accepted,
			"edit": map[string]any{"time_limit": "2h"}}, false, false, accepted},
		"an acceptEdits schedule moved to auto": {"update_schedule", map[string]any{"id": accepted,
			"edit": map[string]any{"permission_mode": "auto"}}, false, true, accepted},
		"an acceptEdits schedule's prompt changed": {"update_schedule", map[string]any{"id": accepted,
			"edit": map[string]any{"prompt": "Do something else."}}, false, true, accepted},
		"a confirmed auto schedule's ref changed": {"update_schedule", map[string]any{"id": confirmed,
			"edit": map[string]any{"ref": "release"}}, false, true, confirmed},
		"a confirmed auto schedule's golden changed": {"update_schedule", map[string]any{"id": confirmed,
			"edit": map[string]any{"golden": strings.Repeat("9", 32)}}, false, true, confirmed},
		"a confirmed auto schedule given the prompt it has": {"update_schedule", map[string]any{"id": confirmed,
			"edit": map[string]any{"prompt": "Fix it."}}, false, false, confirmed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := &consentBackend{schedulesBackend: newSchedulesBackend()}

			b.mu.Lock()
			auto := b.rows[accepted]
			auto.ID, auto.Name, auto.PermissionMode = confirmed, "confirmed", schedule.PermissionAuto
			b.rows[confirmed] = auto
			auto.ID, auto.Name, auto.PausedAt = unconfirmed, "unconfirmed", time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
			b.rows[unconfirmed] = auto
			edits := b.rows[accepted]
			edits.ID, edits.Name, edits.PausedAt = unaccepted, "unaccepted", time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
			b.rows[unaccepted] = edits
			b.mu.Unlock()

			srv := edge(t, Handler(api.NewWorkspaceOps(newBackend()), api.NewScheduleOps(b, time.Now), "test"),
				grants{"me": token(t, "1001")})
			cs := session(t, srv, "me", "", nil)

			b.mu.Lock()
			before := b.edits + b.fired + len(b.created)
			b.mu.Unlock()

			res := call(t, cs, c.tool, c.args)

			if refused := strings.Contains(textOf(res), "awaiting your confirmation") && res.IsError; refused !=
				c.refused {
				t.Fatalf("%s answered %q (error %t), want refused %t", c.tool, textOf(res), res.IsError, c.refused)
			}

			b.mu.Lock()
			defer b.mu.Unlock()

			// A REFUSAL ACTS ON NOTHING; ANYTHING ELSE SUCCEEDS AND ACTS.
			if acted := b.edits+b.fired+len(b.created) != before; acted == c.refused || !c.refused && res.IsError {
				t.Errorf("%s answered %q (error %t) and acted %t, want refused %t", c.tool, textOf(res), res.IsError,
					acted, c.refused)
			}

			var paused bool

			switch {
			case c.id != "":
				paused = b.rows[c.id].Paused()
			case len(b.created) == 1:
				paused = b.created[0].Paused
			default:
				t.Fatalf("the create reached the backend %d times", len(b.created))
			}

			if paused != c.paused {
				t.Errorf("after %s the schedule is paused %t, want %t", c.tool, paused, c.paused)
			}

			// MADE PAUSED, ITS ANSWER SAYS HOW ITS OWNER CONFIRMS IT.
			if c.tool == "create_schedule" && c.paused && !strings.Contains(textOf(res), "billet ws schedule resume") {
				t.Errorf("a schedule made paused in auto answered %q, want it to say how to confirm it", textOf(res))
			}
		})
	}
}
