package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// edgeSchedules is the API's schedules (#1321), over the ledger and the workspaces Apps that
// prove an owner: a schedule is recorded only once GitHub says its owner may write to its
// repository, by the ids the signed-in person's own.
type edgeSchedules struct {
	a        *alloc.Allocator
	req      *workspacectl.Requests
	settings config.ScheduleSettings
	homes    bool
	// workspaces is an owner's workspace cap, which a schedule's cap of suspended workspaces is
	// held within (#1429); zero is none.
	workspaces int
}

var _ api.Schedules = (*edgeSchedules)(nil)

// newEdgeSchedules is the schedules a control plane running workspaces serves, proving an
// owner through the edge's own workspace requests; nil where it runs none, which the API
// answers as not offered.
func newEdgeSchedules(cfg *config.Config, a *alloc.Allocator, req *workspacectl.Requests) *edgeSchedules {
	if cfg.Server == nil || cfg.Server.Workspaces == nil || req == nil {
		return nil
	}

	return &edgeSchedules{a: a, req: req, settings: cfg.Server.Workspaces.ScheduleSettings(),
		homes: cfg.Server.Workspaces.Homes != nil, workspaces: cfg.Server.Workspaces.MaxPerOwner}
}

// The refusals a schedule's proof answers with, in billet's words.
var (
	refuseScheduleWriter = &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
		Message: "GitHub says you may not write to that repository, so no schedule of it is yours"}
	refuseScheduleNotYou = &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
		Message: "GitHub names another person by your login now; sign in again"}
	refuseScheduleUnproved = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: "GitHub did not say whether you may write to that repository; try again"}
	refuseScheduleNoProof = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "no workspaces App of this deployment can prove who may write to a repository, so it keeps no " +
			"schedule"}
)

func (e *edgeSchedules) quotas() schedule.Quotas {
	return schedule.Quotas{Schedules: e.settings.MaxPerOwner, ConcurrentRuns: e.settings.ConcurrentRuns,
		RunsPerDay: e.settings.RunsPerDay}
}

// Create proves owner may write to the repository, by GitHub's ids, and records the schedule.
func (e *edgeSchedules) Create(ctx context.Context, owner api.WorkspaceOwner, req api.ScheduleCreate) (
	schedule.Schedule, error,
) {
	// A CAP OF SUSPENDED WORKSPACES WITHIN THE OWNER'S WORKSPACE CAP (#1429), refused before GitHub is
	// asked anything.
	limit, err := e.suspendedCap(req.MaxSuspended)
	if err != nil {
		return schedule.Schedule{}, &api.Refusal{Status: http.StatusBadRequest, Code: api.CodeBadRequest,
			Message: err.Error()}
	}

	req.MaxSuspended = limit

	organisation, _, _ := config.SplitRepository(req.Repository)

	proved, err := e.req.ProveNewOwner(ctx, owner.Login, organisation, req.Repository)

	switch {
	case errors.Is(err, workspacectl.ErrRefusedByGitHub):
		return schedule.Schedule{}, refuseScheduleWriter
	case errors.Is(err, workspacectl.ErrNoWriteProof), errors.Is(err, workspacectl.ErrNotConfigured):
		return schedule.Schedule{}, refuseScheduleNoProof
	case err != nil:
		return schedule.Schedule{}, refuseScheduleUnproved
	case proved.User != owner.ID:
		return schedule.Schedule{}, refuseScheduleNotYou
	}

	return e.a.CreateSchedule(ctx, alloc.ScheduleRequest{
		Owner: owner.Login, Organisation: organisation, OwnerID: proved.User, OrganisationID: proved.Organisation,
		Repository: req.Repository, RepositoryID: proved.Repository, Name: req.Name, Ref: req.Ref,
		GoldenID: req.GoldenID, Prompt: req.Prompt, Agent: req.Agent, PermissionMode: req.PermissionMode,
		TimeLimit: req.TimeLimit, End: req.End, KeepHours: req.KeepHours, MaxSuspended: req.MaxSuspended,
		Rule:     req.Rule,
		Timezone: e.settings.Timezone, CreatedBy: strings.ToLower(owner.Login), Paused: req.Paused, By: req.By,
	}, e.quotas())
}

// suspendedCap is a new schedule's cap of suspended workspaces (#1429): n where named, held within its
// owner's workspace cap; where not, the default, or the workspace cap where that is less.
func (e *edgeSchedules) suspendedCap(n int) (int, error) {
	if n == 0 {
		n = schedule.DefaultMaxSuspended
		if e.workspaces > 0 {
			n = min(n, e.workspaces)
		}
	}

	if err := schedule.CheckMaxSuspended(n, e.workspaces); err != nil {
		return 0, err
	}

	return n, nil
}

func (e *edgeSchedules) Schedule(ctx context.Context, id string) (schedule.Schedule, error) {
	return e.a.Schedule(ctx, id)
}

// schedulesListed bounds an owner's schedules listed, deleted ones among them.
const schedulesListed = 500

func (e *edgeSchedules) SchedulesOf(ctx context.Context, ownerID int64, includeDeleted bool) ([]schedule.Schedule,
	error,
) {
	return e.a.SchedulesOf(ctx, ownerID, includeDeleted, schedulesListed)
}

func (e *edgeSchedules) Edit(ctx context.Context, id string, epoch int64, by schedule.Attribution,
	edit func(*schedule.Schedule) error,
) (schedule.Schedule, error) {
	// A RULE WRITTEN AGAIN IS READ IN THE DEPLOYMENT'S TIMEZONE NOW, which an operator may have
	// changed since the schedule was made; AND SO IS ONE WHOSE ZONE NO LONGER LOADS (#1424), which
	// billet paused, so its owner's save resumes it.
	return e.a.EditSchedule(ctx, id, epoch, by, func(s *schedule.Schedule) error {
		before, wasCap := s.Rule, s.MaxSuspended
		if err := edit(s); err != nil {
			return err
		}

		// A CAP CHANGED IS HELD WITHIN THE OWNER'S WORKSPACE CAP NOW (#1429); one left as it was is
		// not judged again by a cap lowered since.
		if s.MaxSuspended != wasCap {
			if err := schedule.CheckMaxSuspended(s.MaxSuspended, e.workspaces); err != nil {
				return fmt.Errorf("%w: %w", alloc.ErrScheduleRefused, err)
			}
		}

		if _, err := time.LoadLocation(s.Timezone); s.Rule != before || err != nil {
			s.Timezone = e.settings.Timezone
		}

		return nil
	})
}

// NoSealingKey says the ledger holds no current sealing key (#1459), false where it cannot tell.
func (e *edgeSchedules) NoSealingKey(ctx context.Context) bool {
	_, err := e.a.CurrentSealingKey(ctx)

	return errors.Is(err, alloc.ErrNoSealingKey)
}

// RunNow fires the schedule now, judged as the controller judges a slot.
func (e *edgeSchedules) RunNow(ctx context.Context, id string, by schedule.Attribution,
	guard func(schedule.Schedule) error,
) (schedule.Run, error) {
	return e.a.RunNow(ctx, id, alloc.Firing{Grace: e.settings.Grace, Quotas: e.quotas(), Homes: e.homes,
		Guard: guard, By: by})
}

func (e *edgeSchedules) Runs(ctx context.Context, scheduleID string, limit int) ([]schedule.Run, error) {
	return e.a.ScheduleRuns(ctx, scheduleID, limit)
}

func (e *edgeSchedules) Run(ctx context.Context, id string) (schedule.Run, error) {
	return e.a.ScheduleRun(ctx, id)
}

func (e *edgeSchedules) Timezone() string { return e.settings.Timezone }

// Held is the names of the workspaces s's runs hold against its cap, none where the ledger could
// not be read, which only leaves the note unsaid: a firing counts them itself.
func (e *edgeSchedules) Held(ctx context.Context, s *schedule.Schedule) []string {
	names, err := e.a.WorkspacesHeldBySchedule(ctx, *s)
	if err != nil {
		return nil
	}

	return names
}

// GoldenTooOld reads the golden s's next run would start from, chosen as the schedule controller
// chooses it (workspacectl.Requests.RunGolden), and reports whether its recorded revision is too
// old for a scheduled run. A golden that cannot be read, or none, is could-not-tell: false.
func (e *edgeSchedules) GoldenTooOld(ctx context.Context, s *schedule.Schedule) bool {
	if e.req == nil {
		return false
	}

	g, err := e.req.RunGolden(ctx, s.GoldenID, s.Repository, s.RepositoryID)

	return err == nil && workspacectl.TooOldForRuns(g)
}
