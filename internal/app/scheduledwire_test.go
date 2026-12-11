package app

import (
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/workspace"
)

// scheduledWorkspace is a scheduled run's workspace in auto, started through the ledger as the
// schedule controller starts one, beside ws, a workspace of its owner's whose home is proved
// mounted: its compute placed, its task recorded.
func scheduledWorkspace(t *testing.T, a *alloc.Allocator, ws workspace.Workspace) workspace.Workspace {
	t.Helper()

	ctx := t.Context()

	if err := a.SetConversationHome(ctx, ws.ID, "cephfs"); err != nil {
		t.Fatalf("SetConversationHome: %v", err)
	}

	quotas := schedule.Quotas{Schedules: 10, ConcurrentRuns: 10, RunsPerDay: 24}

	s, err := a.CreateSchedule(ctx, alloc.ScheduleRequest{
		Owner: ws.Owner, Organisation: ws.Organisation, OwnerID: ws.OwnerID, OrganisationID: ws.OrganisationID,
		Repository: ws.Repository, RepositoryID: ws.RepositoryID, Name: "nightly", Prompt: "Fix it.",
		Agent: schedule.AgentClaudeCode, PermissionMode: schedule.PermissionAuto, TimeLimit: time.Hour,
		End: schedule.EndDestroy, Rule: schedule.Rule{Interval: 1, Unit: schedule.UnitDay, Days: schedule.AllDays,
			At: 9 * 60},
		Timezone: "UTC", CreatedBy: ws.Owner, By: cliHand,
	}, quotas)
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	run, err := a.RunNow(ctx, s.ID, alloc.Firing{Grace: 15 * time.Minute, Homes: true, Quotas: quotas})
	if err != nil {
		t.Fatalf("RunNow: %v", err)
	}

	fired, err := a.Schedule(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}

	_, scheduled, err := a.StartRun(ctx, run.ID, run.Epoch, alloc.ScheduledStart{
		Owner:    alloc.ProvedOwner{User: s.OwnerID, Organisation: s.OrganisationID, Repository: s.RepositoryID},
		GoldenID: ws.GoldenID, CreatedBy: "schedule:" + s.ID, ScheduleEpoch: fired.Epoch,
		Deadline: time.Now().Add(15 * time.Minute),
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	return scheduled
}

// A SCHEDULED RUN'S START ON A HOST OLDER THAN THE WIRE THAT CARRIES ONE (#1321), placed before this
// control plane: never sent, it is ended in billet's own words, so its run says to upgrade the host;
// sent before and its answer lost, it is sent again asking nothing, so the host answers what it
// holds and is never asked a task it would run in a mode it does not take.
func TestAScheduledStartOnAnOlderHostIsEndedOrAskedNothing(t *testing.T) {
	t.Parallel()

	t.Run("never sent", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		ctl, a, wire := controllerOver(t)
		scheduled := scheduledWorkspace(t, a, runningWorkspace(t, ctl, a))

		wire.mu.Lock()
		wire.wires = map[string]int{ctlNode: nodeapi.VersionScheduledRuns - 1}
		before := len(wire.asked)
		wire.mu.Unlock()

		if err := ctl.Pass(ctx); err != nil {
			t.Logf("the pass reported: %v", err)
		}

		cmp, err := a.WorkspaceCompute(ctx, scheduled.CurrentCompute)
		if err != nil || cmp.Phase != workspace.PhaseRefused || cmp.Detail != workspace.NodeTooOldDetail {
			t.Errorf("the start on an older host is %s %q (%v), want refused in billet's words %q", cmp.Phase,
				cmp.Detail, err, workspace.NodeTooOldDetail)
		}

		wire.mu.Lock()
		defer wire.mu.Unlock()

		for _, c := range wire.asked[before:] {
			if c.Kind == nodeapi.CommandWorkspaceLaunch && c.Workspace.Compute == scheduled.CurrentCompute {
				t.Errorf("a start on an older host was sent: %+v", c.Workspace)
			}
		}
	})

	t.Run("sent before", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		ctl, a, wire := controllerOver(t)
		scheduled := scheduledWorkspace(t, a, runningWorkspace(t, ctl, a))

		// SENT AT THE WIRE THAT CARRIES IT, ITS ANSWER LOST: the compute stays launching.
		wire.mu.Lock()
		wire.loseLaunch = true
		wire.mu.Unlock()

		if err := ctl.Pass(ctx); err != nil {
			t.Logf("the first pass reported: %v", err)
		}

		if cmp, err := a.WorkspaceCompute(ctx, scheduled.CurrentCompute); err != nil ||
			cmp.Phase != workspace.PhaseLaunching {
			t.Fatalf("after a lost launch the compute is %s (%v), want launching", cmp.Phase, err)
		}

		wire.mu.Lock()
		wire.wires = map[string]int{ctlNode: nodeapi.VersionScheduledRuns - 1}
		before := len(wire.asked)
		wire.mu.Unlock()

		if err := ctl.Pass(ctx); err != nil {
			t.Logf("the second pass reported: %v", err)
		}

		wire.mu.Lock()
		defer wire.mu.Unlock()

		sent := false

		for _, c := range wire.asked[before:] {
			if c.Kind != nodeapi.CommandWorkspaceLaunch || c.Workspace.Compute != scheduled.CurrentCompute {
				continue
			}

			sent = true

			if c.Workspace.AgentPrompt != "" || c.Workspace.AgentPermissionMode != "" {
				t.Errorf("a launch sent again to an older host asked %q in %q, want nothing",
					c.Workspace.AgentPrompt, c.Workspace.AgentPermissionMode)
			}
		}

		if !sent {
			t.Errorf("a launch sent before was not asked again of the older host: %v",
				strings.Join(kindsOf(wire.asked[before:]), ", "))
		}
	})
}

// kindsOf is each command's kind, for a failure's message.
func kindsOf(cmds []nodeapi.Command) []string {
	out := make([]string, 0, len(cmds))
	for i := range cmds {
		out = append(out, string(cmds[i].Kind))
	}

	return out
}
