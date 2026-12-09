package app

import (
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A GOLDEN'S REVISION IS RECORDED AS ITS NODE SAID IT, AT ITS CAPTURE (#1321), only from a process
// at the wire that says it: one below it never says it, so whatever its answer holds is not its
// word, and the golden's revision stays could-not-tell.
func TestACapturesRevisionIsRecordedFromAProcessThatSaysIt(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		speaks, want int
	}{
		"at the wire that says it": {nodeapi.VersionGoldenRevision, 13},
		"below it":                 {nodeapi.VersionGoldenRevision - 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctl, a, wire := controllerOver(t)

			wire.mu.Lock()
			wire.revision = 13
			wire.mu.Unlock()

			if g := capturedGolden(t, ctl, a, wire, nil, c.speaks); g.BarrierRevision != c.want {
				t.Errorf("the golden records revision %d, want %d", g.BarrierRevision, c.want)
			}
		})
	}
}

// A LAUNCH REFUSED FOR A GOLDEN TOO OLD RECORDS THE REVISION ITS FORK PROVED ON THE GOLDEN (#1321):
// what every fork of it proves, which covers a golden captured before its node could say it; a
// process below the wire that says it records nothing.
func TestARefusedLaunchRecordsTheRevisionItsForkProved(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		speaks, revision int
		tooOld           bool
		want             int
	}{
		"at the wire that says it": {speaks: nodeapi.VersionGoldenRevision, revision: 12, tooOld: true, want: 12},
		"below it":                 {speaks: nodeapi.VersionGoldenRevision - 1, revision: 12, tooOld: true},
		// A REVISION NO REFUSAL STANDS BEHIND pins nothing: said beside a launch that started, or
		// beside a refusal for a golden too old that names one a scheduled run takes.
		"beside a start": {speaks: nodeapi.VersionGoldenRevision, revision: 12},
		"too old, at a revision a run would take": {speaks: nodeapi.VersionGoldenRevision, revision: guesthold.ScheduledRevision, tooOld: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			ctl, a, wire := controllerOver(t)
			g := capturedGolden(t, ctl, a, wire, nil, nodeapi.VersionGoldenRevision)

			wire.mu.Lock()
			if c.tooOld {
				wire.goldenTooOld, wire.revision = true, c.revision
			} else {
				wire.launchRevision = c.revision
			}
			wire.wires = map[string]int{ctlNode: c.speaks}
			wire.mu.Unlock()

			if _, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
				Repository: "acme/web", Name: "too-old", GoldenID: g.ID, By: "test"}); err != nil {
				t.Fatalf("Create: %v", err)
			}

			passes(t, ctl, 3)

			if wire.count(nodeapi.CommandWorkspaceLaunch) == 0 {
				t.Fatal("the workspace's launch was never asked")
			}

			back, err := a.Golden(ctx, g.ID)
			if err != nil || back.BarrierRevision != c.want {
				t.Errorf("the golden records revision %d (%v), want %d", back.BarrierRevision, err, c.want)
			}
		})
	}
}

// A SCHEDULE SAYS ITS NEXT RUN'S GOLDEN IS TOO OLD ONLY ON A RECORDED REVISION BELOW THE ONE A
// SCHEDULED RUN NEEDS (#1321), the golden chosen as the schedule controller chooses it: its own,
// or the repository's newest; could-not-tell, or a revision at it, says nothing.
func TestAScheduleSaysItsGoldenIsTooOldOnlyOnARecordedRevision(t *testing.T) {
	t.Parallel()

	below, at := guesthold.ScheduledRevision-1, guesthold.ScheduledRevision

	for name, c := range map[string]struct {
		// older and newer are the revisions recorded on the repository's two goldens, zero none;
		// own names the older as the schedule's own, the newest chosen where it names none.
		older, newer int
		own          bool
		want         bool
	}{
		"the newest recorded below":                 {older: at, newer: below, want: true},
		"the newest recorded at it":                 {older: below, newer: at},
		"the newest not recorded":                   {older: below},
		"its own recorded below, the newest at it":  {older: below, newer: at, own: true, want: true},
		"its own recorded at it, the newest below":  {older: at, newer: below, own: true},
		"its own not recorded, the newest below it": {newer: below, own: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			ctl, a, wire := controllerOver(t)
			older := capturedGolden(t, ctl, a, wire, nil, nodeapi.VersionGoldenRevision-1)
			newer := capturedGolden(t, ctl, a, wire, nil, nodeapi.VersionGoldenRevision-1)

			for _, r := range []struct {
				id       string
				revision int
			}{{older.ID, c.older}, {newer.ID, c.newer}} {
				if recorded, err := a.RecordGoldenRevision(ctx, r.id, r.revision); err != nil ||
					recorded != (r.revision > 0) {
					t.Fatalf("record %s's revision %d: %t (%v)", r.id, r.revision, recorded, err)
				}
			}

			req, err := workspacectl.NewRequests(a, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
				workspacectl.WithWriteAccess(grantedAccess{}))
			if err != nil {
				t.Fatal(err)
			}

			// THE NEWEST IS THE ONE CAPTURED SECOND, as the schedule controller chooses it.
			if g, err := req.RunGolden(ctx, "", "acme/web", older.RepositoryID); err != nil || g.ID != newer.ID {
				t.Fatalf("the repository's newest golden is %s (%v), want %s", g.ID, err, newer.ID)
			}

			e := &edgeSchedules{a: a, req: req, settings: config.ScheduleSettings{Timezone: "UTC", MaxPerOwner: 10,
				ConcurrentRuns: 2, RunsPerDay: 24}}

			s := scheduleOf(t, a, older.RepositoryID, map[bool]string{true: older.ID}[c.own])

			if got := e.GoldenTooOld(ctx, &s); got != c.want {
				t.Errorf("GoldenTooOld = %t, want %t", got, c.want)
			}
		})
	}
}

// scheduleOf is a schedule of acme/web, by repositoryID, naming golden, or none for the newest.
func scheduleOf(t *testing.T, a *alloc.Allocator, repositoryID int64, golden string) schedule.Schedule {
	t.Helper()

	s, err := a.CreateSchedule(t.Context(), alloc.ScheduleRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: provedOctocat.User, OrganisationID: provedOctocat.Organisation,
		Repository: "acme/web", RepositoryID: repositoryID, Name: "nightly", GoldenID: golden, Prompt: "Fix it.",
		Agent: schedule.AgentClaudeCode, PermissionMode: schedule.PermissionAuto, TimeLimit: time.Hour,
		End: schedule.EndDestroy, Rule: schedule.Rule{Interval: 1, Unit: schedule.UnitDay, Days: schedule.AllDays,
			At: 9 * 60},
		Timezone: "UTC", CreatedBy: "octocat", By: cliHand,
	}, schedule.Quotas{Schedules: 10, ConcurrentRuns: 2, RunsPerDay: 24})
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	return s
}
