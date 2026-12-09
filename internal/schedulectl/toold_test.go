package schedulectl

import (
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/workspace"
)

// A RUN THAT FINDS ROOM ONLY ON HOSTS OLDER THAN THE CONTROL PLANE IS HELD WITHIN ITS WINDOW AND THEN
// ENDS node_too_old (#1321), saying to upgrade them, never start_window_passed: a host below the
// scheduled runs' wire carries none as this billet runs one.
func TestARunWithRoomOnlyOnOlderHostsEndsNodeTooOld(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)

	epoch, err := h.a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: host, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12,
		WireMax: nodeapi.VersionScheduledRuns - 1, WireVersion: nodeapi.VersionScheduledRuns - 1, RunsWorkspaces: true,
		BuildsGoldens: true, SuspendsWorkspaces: true, GoldenStore: store,
	})
	if err == nil {
		// ITS FINGERPRINT AGAIN, under the registration that replaced the one it was recorded by.
		err = h.a.RecordNodeFingerprint(t.Context(), host, epoch, image, fingerprint)
	}

	if err != nil {
		t.Fatalf("register the host a wire behind: %v", err)
	}

	// THERE IS ROOM ON THE OLDER HOST, for a workspace that needs no newer wire.
	goldens, err := h.a.PublishedGoldens(t.Context())
	if err != nil || len(goldens) != 1 {
		t.Fatalf("the harness's published goldens are %+v (%v), want one", goldens, err)
	}

	if _, _, err := h.a.CreateWorkspace(t.Context(), alloc.CreateRequest{Owner: "octocat", Organisation: "acme",
		OwnerID: ownerID, OrganisationID: orgID, RepositoryID: repoID, Repository: repository, Name: "plain",
		GoldenID: goldens[0].ID, CreatedBy: "test"}); err != nil {
		t.Fatalf("a plain workspace on the older host was refused: %v", err)
	}

	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	h.clock.set(slot)
	h.pass(t)

	if run := h.only(t); run.State != schedule.RunFiring || run.WorkspaceID != "" {
		t.Fatalf("within its window the run is %+v, want held firing with no workspace", run)
	}

	h.clock.set(slot.Add(20 * time.Minute))
	h.pass(t)

	if run := h.only(t); run.State != schedule.RunEnded || run.Outcome != schedule.OutcomeFailed ||
		run.Reason != schedule.ReasonNodeTooOld {
		t.Errorf("past its window the run is %s/%s/%s, want ended failed node_too_old", run.State, run.Outcome,
			run.Reason)
	}
}

// A RUN WHOSE GOLDEN ITS NODE SAID IS TOO OLD FOR IT ENDS golden_too_old (#1321), saying to build the
// golden again: the plane recorded the refusal in its own words on the run's compute, and nothing
// of the task ran. A start refused in other words is the workspace failing, as before.
func TestARunWhoseGoldenIsTooOldEndsGoldenTooOld(t *testing.T) {
	t.Parallel()

	for detail, want := range map[string]struct {
		outcome schedule.Outcome
		reason  schedule.Reason
	}{
		workspace.GoldenTooOldDetail:          {schedule.OutcomeFailed, schedule.ReasonGoldenTooOld},
		workspace.NodeTooOldDetail:            {schedule.OutcomeFailed, schedule.ReasonNodeTooOld},
		workspace.ModeUnsavedDetail:           {schedule.OutcomeRefused, schedule.ReasonModeUnsaved},
		"the node proved nothing started: no": {schedule.OutcomeFailed, schedule.ReasonWorkspaceFailed},
	} {
		h := newHarness(t, schedule.EndDestroy, 0)
		ctx := t.Context()

		slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
		h.clock.set(slot)
		h.pass(t)

		run := h.only(t)
		if run.State != schedule.RunStarting || run.ComputeID == "" {
			t.Fatalf("the run is %+v, want starting on a compute", run)
		}

		cmp, err := h.a.WorkspaceCompute(ctx, run.ComputeID)
		if err != nil {
			t.Fatal(err)
		}

		epoch, err := h.a.MarkComputeLaunching(ctx, cmp.ID, cmp.Epoch, holder)
		if err == nil {
			err = h.a.MarkComputeRefused(ctx, cmp.ID, epoch, detail, false)
		}

		if err != nil {
			t.Fatalf("refuse the run's compute: %v", err)
		}

		h.clock.set(slot.Add(time.Minute))
		h.pass(t)

		if got := h.only(t); got.State != schedule.RunEnded || got.Outcome != want.outcome ||
			got.Reason != want.reason {
			t.Errorf("a start refused %q ends the run %s/%s/%s, want %s %s", detail, got.State, got.Outcome,
				got.Reason, want.outcome, want.reason)
		}
	}
}

// A RUN OF A SCHEDULE SAVED IN THE DEFAULT MODE BEFORE IS REFUSED mode_unsaved (#1321), before
// anything is proved or made: never started in a mode its owner did not choose.
func TestARunOfAScheduleSavedInTheDefaultIsRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)

	s, err := h.a.EditSchedule(t.Context(), h.s.ID, h.s.Epoch, cliHand, func(s *schedule.Schedule) error {
		s.PermissionMode = schedule.PermissionDefault

		return nil
	})
	if err != nil {
		t.Fatalf("save the schedule in the default, as one saved before: %v", err)
	}

	h.s = s

	// GITHUB WOULD REFUSE ITS OWNER, so a run judged after its proof would say so instead.
	h.access.set(github.ErrNoWriteAccess)
	h.clock.set(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))
	h.pass(t)

	if run := h.only(t); run.State != schedule.RunEnded || run.Outcome != schedule.OutcomeRefused ||
		run.Reason != schedule.ReasonModeUnsaved || run.WorkspaceID != "" {
		t.Errorf("a run of a schedule saved in the default is %s/%s/%s on %q, want refused mode_unsaved with no "+
			"workspace", run.State, run.Outcome, run.Reason, run.WorkspaceID)
	}
}

// A RUN WHOSE GOLDEN NO HOST CAN RESTORE ANY MORE IS HELD WITHIN ITS WINDOW AND THEN ENDS golden_stale (#1678),
// saying to rebuild it, never start_window_passed: its one host has room, and a fingerprint other than
// the golden's, as a converge to another Firecracker leaves it.
func TestARunWhoseGoldenIsStaleEndsGoldenStale(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)

	epoch, err := h.a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: host, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12,
		WireMax: nodeapi.Version, WireVersion: nodeapi.Version, RunsWorkspaces: true,
		BuildsGoldens: true, SuspendsWorkspaces: true, GoldenStore: store,
	})
	if err == nil {
		err = h.a.RecordNodeFingerprint(t.Context(), host, epoch, image, "sha256:another")
	}

	if err != nil {
		t.Fatalf("register the host under another fingerprint: %v", err)
	}

	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	h.clock.set(slot)
	h.pass(t)

	if run := h.only(t); run.State != schedule.RunFiring || run.WorkspaceID != "" {
		t.Fatalf("within its window the run is %+v, want held firing with no workspace", run)
	}

	h.clock.set(slot.Add(20 * time.Minute))
	h.pass(t)

	if run := h.only(t); run.State != schedule.RunEnded || run.Reason != schedule.ReasonGoldenStale {
		t.Errorf("past its window the run is %s/%s/%s, want ended golden_stale", run.State, run.Outcome, run.Reason)
	}
}
