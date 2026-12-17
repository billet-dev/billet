// Package api is the control plane's HTTP API (ADR-035): what the app, and the
// CLI and MCP acting for a person, read. The edge authenticates every request
// before it reaches this package and puts the request's grant in its context;
// this package authorises every request for what it names, from that grant, and
// refuses one that carries none.
//
// The response types here are the API's schema: scripts/openapigen writes
// openapi.json from them and the route table, and a test holds the committed
// file to what the types generate.
package api

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	_ "embed"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/workspace"
)

// Schema is the API's OpenAPI document, as scripts/openapigen writes it.
//
//go:embed openapi.json
var Schema []byte

// Jobs is where the API reads jobs from: the ledger, through the allocator, in a
// deployment.
type Jobs interface {
	// List is one page of ListJobs.
	List(ctx context.Context, f alloc.JobFilter, after alloc.JobCursor, limit int) ([]alloc.JobSummary, error)
	// RunJobs is at most limit of the jobs that started in one run, which GitHub numbers once
	// across every repository, oldest first (alloc.ListRunJobs).
	RunJobs(ctx context.Context, run int64, limit int) ([]alloc.JobSummary, error)
	// Record is one job's record (jobrecord.Read), read only once admit says its
	// repository may be seen: jobrecord.ErrNotAdmitted for one it refuses,
	// alloc.ErrLeaseNotFound for a lease never assigned a job, and any other error
	// could-not-tell.
	Record(ctx context.Context, lease string, admit func(alloc.JobRepository) bool) (jobrecord.Record, error)
	// Admission is what one job's history is admitted by now (#519), alloc.ErrLeaseNotFound for a
	// lease never assigned a job.
	Admission(ctx context.Context, lease string) (alloc.JobRepository, error)
	// Facts is every job that started in [from, until), every repository's, newest start
	// first, and whether the window held more than one read takes (alloc.JobFacts). It reads
	// nothing of ctx but its end: one read is shared by every caller of the statistics, begun
	// under whichever asked first.
	Facts(ctx context.Context, from, until time.Time) ([]alloc.JobFact, bool, error)
	// EarliestStart is the earliest start any job's history records, and false when it
	// records none (alloc.EarliestJobStart). It reads nothing of ctx but its end, as Facts.
	EarliestStart(ctx context.Context) (time.Time, bool, error)
	// Counts is how many jobs were assigned in [from, until), every repository's, by what
	// their state is worded from, and whether the window held more jobs than one count
	// reads (alloc.CountJobStates). It reads nothing of ctx but its end, as Facts.
	Counts(ctx context.Context, from, until time.Time) ([]alloc.JobStateCount, bool, error)
	// ScopedFacts and ScopedCounts are Facts and Counts for the jobs of owners' every
	// repository and of repos alone, each read to the same bound (alloc.ScopedJobFacts), so a
	// person's figures and whether they are partial are their own jobs' when a shared read
	// was cut.
	ScopedFacts(ctx context.Context, from, until time.Time, scope alloc.ReadScope) ([]alloc.JobFact, bool, error)
	ScopedCounts(ctx context.Context, from, until time.Time, scope alloc.ReadScope) ([]alloc.JobStateCount, bool, error)
	// Series is one job's series (jobrecord.ReadSeries), read only once admit says its
	// repository may be seen: jobrecord.ErrNotAdmitted for one it refuses,
	// alloc.ErrLeaseNotFound for a lease never assigned a job, and any other error
	// could-not-tell.
	Series(ctx context.Context, lease string, admit func(alloc.JobRepository) bool) (jobrecord.Series, error)
}

// Route is one route of the API: its method and pattern, what it answers with,
// and the query parameters it reads. The handler and the schema are both built
// from Routes, so the schema cannot name a route that is not served.
type Route struct {
	Method, Pattern, OperationID, Summary string
	// Refusals are the error statuses the route answers with besides 401 and
	// 503, which every route can.
	Refusals []int
	// RetryAfter are the refusals whose answer may carry a Retry-After in whole seconds, rounded up: a
	// rate's quota, or work in flight (#1244).
	RetryAfter []int
	// Response is a value of the type a 200 answers with.
	Response any
	// Parameters are the query parameters, in order.
	Parameters []Parameter
	// PathParameter, when set, is the one {name} in the pattern.
	PathParameter string
	// Withheld, when set, are members of Response's type the route never
	// answers with.
	Withheld []string
	// Status is the success's status, 200 when zero.
	Status int
	// Request, when set, is a value of the type the route's JSON body is, and RequestOptional says
	// the route also takes none at all.
	Request         any
	RequestOptional bool
	// ApplicationKey says the route is an application's, reached only with its key:
	// a person's session or token is refused there, so the document offers only the
	// applicationKey scheme.
	ApplicationKey bool
	// SessionOnly says the route answers a person's session alone, refusing their token, so
	// the document offers only the session scheme.
	SessionOnly bool
}

// Parameter is one query parameter, and whether a request must give it.
type Parameter struct {
	Name, Description, Format string
	Required                  bool
}

// baseRoutes is every route of the API but an application's browser sessions'.
func baseRoutes() []Route {
	return []Route{
		{Method: http.MethodGet, Pattern: "/api/v1/session", OperationID: "getSession",
			Summary: "Who the request is for and what they may see", Response: SessionResponse{}},
		{Method: http.MethodGet, Pattern: "/api/v1/jobs", OperationID: "listJobs",
			Summary: "The jobs the caller may see, newest assignment first", Response: JobList{},
			Parameters: listParameters, Refusals: []int{http.StatusBadRequest}},
		{Method: http.MethodGet, Pattern: "/api/v1/jobs/stats", OperationID: "getJobStats",
			Summary: "How long the jobs the caller may see waited and ran, tier by tier, and the slowest " +
				"workflows, over the jobs that started in a window", Response: JobStats{},
			Parameters: statsParameters, Refusals: []int{http.StatusBadRequest, http.StatusTooManyRequests}},
		{Method: http.MethodGet, Pattern: "/api/v1/jobs/trends", OperationID: "getJobTrends",
			Summary: "How the jobs the caller may see that started in a window went over it, bucket by " +
				"bucket: results, and wait and run at p50 and p90, and split by tier or workflow where asked",
			Response:   JobTrends{},
			Parameters: trendsParameters, Refusals: []int{http.StatusBadRequest, http.StatusTooManyRequests}},
		{Method: http.MethodGet, Pattern: "/api/v1/jobs/energy", OperationID: "getJobEnergy",
			Summary: "The energy of the jobs the caller may see that started in a window, each source apart: " +
				"the whole window, bucket by bucket, and by tier, workflow, repository and host", Response: JobEnergy{},
			Parameters: statsParameters[:3], Refusals: []int{http.StatusBadRequest, http.StatusTooManyRequests}},
		{Method: http.MethodGet, Pattern: "/api/v1/jobs/caches", OperationID: "getJobCaches",
			Summary: "What each cache did for the jobs the caller may see that started in a window, and each " +
				"repository's warm and cold restores", Response: JobCaches{},
			Parameters: statsParameters[:3], Refusals: []int{http.StatusBadRequest, http.StatusTooManyRequests}},
		{Method: http.MethodGet, Pattern: "/api/v1/jobs/rightsize", OperationID: "getJobRightsize",
			Summary: "A tier recommended for each job the caller may see that started in a window, from what its " +
				"runs measurably used, by the thresholds the report states", Response: RightsizeReport{},
			Parameters: statsParameters[:3],
			Refusals:   []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusNotImplemented}},
		{Method: http.MethodGet, Pattern: "/api/v1/jobs/counts", OperationID: "getJobCounts",
			Summary: "How many of the jobs the caller may see were assigned in a window, by state and " +
				"GitHub's result", Response: JobCounts{},
			Parameters: countsParameters, Refusals: []int{http.StatusBadRequest, http.StatusTooManyRequests}},
		{Method: http.MethodGet, Pattern: "/api/v1/jobs/{lease}/usage", OperationID: "getJobUsage",
			Summary: "What one job's host measured it use over its run, sample by sample, thinned to a " +
				"bounded number of points with every total kept", Response: JobUsageSeries{}, PathParameter: "lease",
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusTooManyRequests}},
		{Method: http.MethodGet, Pattern: "/api/v1/jobs/{lease}/logs", OperationID: "getJobLog",
			Summary:  "One job's log as the control plane's index holds it: its steps and the lines of each",
			Response: JobLog{}, PathParameter: "lease",
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusTooManyRequests,
				http.StatusNotImplemented}},
		{Method: http.MethodGet, Pattern: "/api/v1/jobs/{lease}/logs/lines", OperationID: "getJobLogLines",
			Summary: "Lines of one job's log, read from the node that ran it", Response: JobLogLines{},
			PathParameter: "lease", Parameters: logLinesParameters,
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusTooManyRequests,
				http.StatusNotImplemented}},
		{Method: http.MethodGet, Pattern: "/api/v1/logs/search", OperationID: "searchJobLogs",
			Summary: "The lines of the logs of the jobs the caller may see that started in a window which " +
				"hold a query's terms, newest first, each with its text read from the node that ran it",
			Response: LogSearch{}, Parameters: logSearchParameters,
			Refusals: []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusNotImplemented}},
		{Method: http.MethodGet, Pattern: "/api/v1/jobs/{lease}/terminal", OperationID: "getJobTerminal",
			Summary: "Whether you may open a terminal in a running job's VM now, as the person who triggered " +
				"its run, and where", Response: JobTerminal{}, PathParameter: "lease",
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict,
				http.StatusTooManyRequests, http.StatusNotImplemented}},
		{Method: http.MethodGet, Pattern: "/api/v1/alerts", OperationID: "getAlerts",
			Summary: "The deployment's alert rules and the newest notices about jobs the caller may see; " +
				"read-only", Response: AlertsResponse{},
			Refusals: []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusNotImplemented}},
		{Method: http.MethodGet, Pattern: "/api/v1/fleet", OperationID: "getFleet",
			Summary: "The deployment's hosts, what the ledger charges each, and each tier's queue; only to the " +
				"people server.edge.fleet.viewers names and, with org_admins, to the owners of the organisations " +
				"served whole as GitHub said at the sign-in or the last recheck (503 access_untold when it " +
				"could not say)", Response: Fleet{},
			Refusals: []int{http.StatusBadRequest, http.StatusTooManyRequests}},
		{Method: http.MethodGet, Pattern: "/api/v1/runs/{run}", OperationID: "getRun",
			Summary:  "One of GitHub's workflow runs: its jobs the caller may see, attempt by attempt",
			Response: RunJobs{}, PathParameter: "run", Parameters: runParameters,
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound}},
		{Method: http.MethodGet, Pattern: "/api/v1/jobs/{lease}", OperationID: "getJob", Summary: "One job's record",
			Response: jobrecord.Record{}, PathParameter: "lease", Withheld: jobrecord.WithheldFromReaders,
			Refusals: []int{http.StatusNotFound}},
		{Method: http.MethodGet, Pattern: "/api/v1/workspaces", OperationID: "listWorkspaces",
			Summary: "The caller's own workspaces, or those shared with them, newest first", Response: WorkspaceList{},
			Parameters: []Parameter{{Name: "all", Description: "true includes destroyed and failed workspaces"},
				{Name: "shared", Description: "true lists the workspaces shared with the caller instead of their own"}},
			Refusals: []int{http.StatusNotImplemented, http.StatusTooManyRequests}},
		{Method: http.MethodPost, Pattern: "/api/v1/workspaces", OperationID: "createWorkspace",
			Summary: "Record a workspace for the caller; the control plane starts it", Response: WorkspaceResponse{},
			Status: http.StatusAccepted, Request: CreateWorkspaceRequest{},
			Refusals: []int{http.StatusConflict, http.StatusNotImplemented}},
		{Method: http.MethodGet, Pattern: "/api/v1/workspace-hosts", OperationID: "listWorkspaceHosts",
			Summary: "The hosts a create of a repository may name, by the judgement a create naming each makes: " +
				"room, full or no_golden, and free figures only for the people who see the deployment's fleet",
			Response: HostChoicesResponse{},
			Parameters: []Parameter{{Name: "repository", Description: "owner/name", Required: true},
				{Name: "golden", Description: "the golden the create names; empty is the one it would start from"},
				{Name: "size", Description: "the size of the repository's golden the create asks for, by the name " +
					"its .billet/golden.yaml declares it by; not with golden; empty is the size it would start from"},
				{Name: "task", Description: "true when the create gives its agent a task, which needs a newer host"}},
			Refusals: []int{http.StatusBadRequest, http.StatusForbidden, http.StatusConflict,
				http.StatusNotImplemented, http.StatusTooManyRequests}, SessionOnly: true},
		{Method: http.MethodGet, Pattern: "/api/v1/workspaces/{id}", OperationID: "getWorkspace",
			Summary: "One of the caller's workspaces, or one shared with them", Response: WorkspaceResponse{},
			PathParameter: "id", Refusals: []int{http.StatusNotFound, http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodDelete, Pattern: "/api/v1/workspaces/{id}", OperationID: "removeWorkspace",
			Summary: "Record a request to destroy one of the caller's workspaces", Response: WorkspaceResponse{},
			PathParameter: "id", Status: http.StatusAccepted,
			Parameters: []Parameter{{Name: "discard", Description: "true removes it whatever its checkout holds " +
				"that is nowhere else; without it, a checkout with such work, or one that cannot be read, refuses"}},
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict,
				http.StatusNotImplemented, http.StatusServiceUnavailable, http.StatusTooManyRequests}},
		{Method: http.MethodPost, Pattern: "/api/v1/workspaces/{id}/fork", OperationID: "forkWorkspace",
			Summary: "Record a fork of one of the caller's running workspaces", Response: WorkspaceResponse{},
			PathParameter: "id", Status: http.StatusAccepted, Request: ForkWorkspaceRequest{},
			Refusals: []int{http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodGet, Pattern: "/api/v1/workspaces/{id}/terminal", OperationID: "getWorkspaceTerminal",
			Summary: "Whether you may open a terminal in a running workspace now, as its owner or a collaborator, " +
				"and where", Response: WorkspaceTerminal{}, PathParameter: "id",
			Refusals: []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
				http.StatusConflict, http.StatusTooManyRequests, http.StatusNotImplemented,
				http.StatusServiceUnavailable}},
		{Method: http.MethodPost, Pattern: "/api/v1/workspaces/{id}/suspend", OperationID: "suspendWorkspace",
			Summary: "Record a request to suspend one of the caller's workspaces; with end_holders, the processes " +
				"holding its home are ended rather than the suspension refused for them",
			Response: WorkspaceResponse{}, PathParameter: "id", Status: http.StatusAccepted,
			Request: SuspendWorkspaceRequest{}, RequestOptional: true,
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodPost, Pattern: "/api/v1/workspaces/{id}/resume", OperationID: "resumeWorkspace",
			Summary:  "Record a request to resume one of the caller's suspended workspaces",
			Response: WorkspaceResponse{}, PathParameter: "id", Status: http.StatusAccepted,
			Refusals: []int{http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodPost, Pattern: "/api/v1/workspaces/{id}/recover", OperationID: "recoverWorkspace",
			Summary: "Record a request to recover one of the caller's workspaces that needs recovery: started again " +
				"from a current golden on its old checkout, its process memory, its old system disk and its " +
				"suspensions given up; acknowledge_loss is required of every client but billet's own",
			Response: WorkspaceResponse{}, PathParameter: "id", Status: http.StatusAccepted,
			Request: RecoverWorkspaceRequest{}, RequestOptional: true,
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodPost, Pattern: "/api/v1/workspaces/{id}/agent/start", OperationID: "startWorkspaceAgent",
			Summary: "Start the coding agent of one of the caller's running workspaces, or one shared with them as " +
				"a collaborator, again on its conversation; with restart, end a running one's session first. Its " +
				"guest carries it out after this answer, and the workspace's agent shows what became of it",
			Response: StartAgentResponse{}, PathParameter: "id", Status: http.StatusAccepted,
			Request: StartAgentRequest{}, RequestOptional: true, Refusals: []int{http.StatusBadRequest, http.StatusForbidden,
				http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented, http.StatusTooManyRequests,
				http.StatusServiceUnavailable}},
		{Method: http.MethodPost, Pattern: "/api/v1/workspaces/{id}/agent/task", OperationID: "giveWorkspaceTask",
			Summary: "Give the coding agent of one of the caller's own running workspaces a task, asked as its " +
				"conversation's next turn in the permission mode named (auto by default); refused while the agent " +
				"says it is working unless interrupt ends what it is doing. Its guest carries it out after this " +
				"answer, the workspace's agent shows what became of it, and an agent that crashes on it is not told " +
				"to go on",
			Response: GiveTaskResponse{}, PathParameter: "id", Status: http.StatusAccepted,
			Request: GiveTaskRequest{}, Refusals: []int{http.StatusBadRequest, http.StatusForbidden,
				http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented, http.StatusTooManyRequests,
				http.StatusServiceUnavailable}},
		{Method: http.MethodPost, Pattern: "/api/v1/workspaces/{id}/tasks/{task}/confirm",
			OperationID: "confirmWorkspaceTask",
			Summary: "Confirm the task an MCP client asked for the agent of one of the caller's own workspaces, " +
				"its recorded words alone: it rides the workspace's first launch where that is not yet sent, or " +
				"is its running agent's next turn, refused while the agent says it is working unless interrupt",
			Response: ConfirmTaskResponse{}, PathParameter: "id", Status: http.StatusAccepted,
			Request: ConfirmTaskRequest{}, RequestOptional: true, Refusals: []int{http.StatusBadRequest,
				http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented,
				http.StatusTooManyRequests, http.StatusServiceUnavailable}},
		{Method: http.MethodPost, Pattern: "/api/v1/workspaces/{id}/tasks/{task}/discard",
			OperationID: "discardWorkspaceTask",
			Summary: "Discard the task an MCP client asked for the agent of one of the caller's own workspaces; " +
				"nothing is asked of the agent",
			Response: WaitingTask{}, PathParameter: "id", Refusals: []int{http.StatusForbidden, http.StatusNotFound,
				http.StatusConflict, http.StatusNotImplemented, http.StatusTooManyRequests,
				http.StatusServiceUnavailable}},
		{Method: http.MethodPut, Pattern: "/api/v1/workspaces/{id}/shares", OperationID: "shareWorkspace",
			Summary: "Share one of the caller's workspaces with a person, or with everyone who may write its " +
				"repository, as viewer or collaborator; a collaborator drives its agent on the caller's sign-in",
			Response: ShareResponse{}, PathParameter: "id", Request: ShareRequest{},
			Refusals: []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusConflict,
				http.StatusNotImplemented, http.StatusTooManyRequests}},
		{Method: http.MethodDelete, Pattern: "/api/v1/workspaces/{id}/shares", OperationID: "unshareWorkspace",
			Summary:  "Revoke a share of one of the caller's workspaces; what it opened ends at once",
			Response: ShareResponse{}, PathParameter: "id",
			Parameters: []Parameter{{Name: "login", Description: "the person the share names, by GitHub login"},
				{Name: "github_id", Description: "the person the share names, by GitHub's id, which a login " +
					"renamed and taken cannot confuse"},
				{Name: "writers", Description: "true revokes the share with everyone who may write its repository"}},
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict,
				http.StatusNotImplemented}},
		{Method: http.MethodPost, Pattern: "/api/v1/homes/{org}/removal", OperationID: "requestHomeRemoval",
			Summary: "Ask that the caller's own home in one organisation, by its GitHub id, be removed: recorded " +
				"and held for an operator, who carries it out or declines it, while no workspace of the caller's " +
				"is created there. The body confirms the organisation's id; an open removal is answered as it is",
			Response: HomeRemovalResponse{}, Request: HomeRemovalRequestBody{}, PathParameter: "org",
			Status: http.StatusAccepted,
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict,
				http.StatusNotImplemented}},
		{Method: http.MethodGet, Pattern: "/api/v1/homes/{org}/removal", OperationID: "getHomeRemoval",
			Summary:  "The caller's own removal of their home in one organisation: the one open, else the newest",
			Response: HomeRemovalResponse{}, PathParameter: "org",
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusNotImplemented}},
		{Method: http.MethodPost, Pattern: "/api/v1/golden-requests", OperationID: "requestGolden",
			Summary: "Ask for the first golden of a repository the caller may write that has none of its own; an " +
				"operator approves it by building it, or builds it as it is asked where server.workspaces.goldens " +
				"pre-approves the repository. A second request while one is open answers that one, pending",
			Response: GoldenRequestResponse{}, Request: GoldenRequestBody{},
			Refusals: []int{http.StatusBadRequest, http.StatusForbidden, http.StatusConflict,
				http.StatusNotImplemented, http.StatusTooManyRequests, http.StatusServiceUnavailable}},
		{Method: http.MethodGet, Pattern: "/api/v1/golden-requests", OperationID: "listGoldenRequests",
			Summary:  "The caller's own requests for a repository's first golden, newest first",
			Response: GoldenRequestList{}, Refusals: []int{http.StatusNotImplemented,
				http.StatusServiceUnavailable}},
		{Method: http.MethodGet, Pattern: "/api/v1/golden-requests/{id}", OperationID: "getGoldenRequest",
			Summary: "One of the caller's own requests for a repository's first golden", Response: GoldenRequest{},
			PathParameter: "id", Refusals: []int{http.StatusNotFound, http.StatusNotImplemented,
				http.StatusServiceUnavailable}},
		{Method: http.MethodDelete, Pattern: "/api/v1/golden-requests/{id}", OperationID: "cancelGoldenRequest",
			Summary:  "Withdraw one of the caller's own requests for a first golden while it is not yet decided",
			Response: GoldenRequest{}, PathParameter: "id", Refusals: []int{http.StatusNotFound,
				http.StatusConflict, http.StatusNotImplemented, http.StatusServiceUnavailable}},
		{Method: http.MethodGet, Pattern: "/api/v1/schedules", OperationID: "listSchedules",
			Summary: "The caller's own schedules, by name", Response: ScheduleList{},
			Parameters: []Parameter{{Name: "all", Description: "true includes deleted schedules"}},
			Refusals:   []int{http.StatusBadRequest, http.StatusNotImplemented, http.StatusServiceUnavailable}},
		{Method: http.MethodPost, Pattern: "/api/v1/schedules", OperationID: "createSchedule",
			Summary: "Record a schedule of the caller's, which opens a workspace and starts its agent on a " +
				"prompt at each slot", Response: ScheduleResponse{}, Status: http.StatusCreated,
			Request: ScheduleRequest{}, Refusals: []int{http.StatusBadRequest, http.StatusForbidden,
				http.StatusNotImplemented, http.StatusTooManyRequests, http.StatusServiceUnavailable}},
		{Method: http.MethodGet, Pattern: "/api/v1/schedules/{id}", OperationID: "getSchedule",
			Summary: "One of the caller's schedules", Response: ScheduleResponse{}, PathParameter: "id",
			Refusals: []int{http.StatusNotFound, http.StatusNotImplemented, http.StatusServiceUnavailable}},
		{Method: http.MethodPatch, Pattern: "/api/v1/schedules/{id}", OperationID: "editSchedule",
			Summary: "Change, pause or resume one of the caller's schedules", Response: ScheduleResponse{},
			PathParameter: "id", Request: ScheduleEdit{}, Refusals: []int{http.StatusBadRequest,
				http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented, http.StatusServiceUnavailable}},
		{Method: http.MethodDelete, Pattern: "/api/v1/schedules/{id}", OperationID: "deleteSchedule",
			Summary: "Delete one of the caller's schedules; its runs' history is kept", Response: ScheduleResponse{},
			PathParameter: "id", Refusals: []int{http.StatusNotFound, http.StatusConflict,
				http.StatusNotImplemented, http.StatusServiceUnavailable}},
		{Method: http.MethodPost, Pattern: "/api/v1/schedules/{id}/run", OperationID: "runScheduleNow",
			Summary: "Fire one of the caller's schedules now; the run is recorded whatever its quotas say, " +
				"at most six a minute, a call past them refused and recorded nowhere",
			Response: RunResponse{}, PathParameter: "id", Status: http.StatusAccepted,
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusTooManyRequests,
				http.StatusNotImplemented, http.StatusServiceUnavailable},
			RetryAfter: []int{http.StatusTooManyRequests}},
		{Method: http.MethodGet, Pattern: "/api/v1/schedules/{id}/runs", OperationID: "listScheduleRuns",
			Summary: "One of the caller's schedules' runs, newest first", Response: RunList{}, PathParameter: "id",
			Refusals: []int{http.StatusNotFound, http.StatusNotImplemented, http.StatusServiceUnavailable}},
		{Method: http.MethodGet, Pattern: "/api/v1/schedules/{id}/runs/{run}", OperationID: "getScheduleRun",
			Summary: "One run of one of the caller's schedules", Response: RunResponse{}, PathParameter: "id",
			Refusals: []int{http.StatusNotFound, http.StatusNotImplemented, http.StatusServiceUnavailable}},
		{Method: http.MethodGet, Pattern: "/api/v1/secrets", OperationID: "listSecrets",
			Summary: "The workspace secrets the caller may see for a repository: their own in its organisation, " +
				"and the repository's when GitHub says they are its admin; never a value",
			Response: SecretList{}, Parameters: []Parameter{{Name: "repository", Description: "owner/name",
				Required: true}},
			Refusals: []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound,
				http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodPost, Pattern: "/api/v1/secrets", OperationID: "declareSecret",
			Summary:  "Declare a name the caller's own workspaces, or a repository's, receive; with no value yet",
			Response: SecretDeclaration{}, Status: http.StatusCreated, Request: DeclareSecretBody{},
			Refusals: []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusConflict,
				http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodGet, Pattern: "/api/v1/secrets/{id}", OperationID: "getSecret",
			Summary: "One workspace secret's declaration, never its value", Response: SecretDeclaration{},
			PathParameter: "id", Refusals: []int{http.StatusNotFound, http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodDelete, Pattern: "/api/v1/secrets/{id}", OperationID: "removeSecret",
			Summary: "Remove a workspace secret and erase its value", Response: SecretDeclaration{},
			PathParameter: "id", Refusals: []int{http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodPut, Pattern: "/api/v1/secrets/{id}/value", OperationID: "setSecretValue",
			Summary: "Seal the next version of a workspace secret's value", Response: SecretDeclaration{},
			PathParameter: "id", Request: SecretValueBody{},
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict,
				http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodPut, Pattern: "/api/v1/secrets/{id}/repositories", OperationID: "setSecretRepositories",
			Summary: "Replace the repositories the caller's own secret reaches: those it keeps by id, and those " +
				"it adds by name, each proved", Response: SecretDeclaration{},
			PathParameter: "id", Request: SecretRepositoriesBody{},
			Refusals: []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusConflict,
				http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodGet, Pattern: "/api/v1/application", OperationID: "getApplication",
			Summary:  "The application whose key the request presented, its quotas, and that key",
			Response: ApplicationResponse{}, Refusals: []int{http.StatusNotImplemented}, ApplicationKey: true},
		{Method: http.MethodPut, Pattern: "/api/v1/application/embed-origins", OperationID: "setEmbedOrigins",
			Summary:  "Replace the https origins that may frame the application's sessions' live view",
			Response: EmbedOriginsResponse{}, Request: EmbedOriginsRequest{},
			Refusals:       []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusNotImplemented},
			ApplicationKey: true, RetryAfter: []int{http.StatusTooManyRequests}},
	}
}

// Routes is every route of the API.
func Routes() []Route {
	return slices.Concat(baseRoutes(), browserRoutes(), contextRoutes(), contextRunRoutes(), reloginRoutes(), keepAliveRoutes(),
		eventRoutes(), auditRoutes(), pushRoutes())
}

// API serves the routes.
type API struct {
	jobs         Jobs
	workspaces   *WorkspaceOps
	schedules    *ScheduleOps
	secrets      *SecretOps
	applications Applications
	// browsers is an application's browser sessions, nil where none run, and cdpOrigin
	// the WebSocket origin their CDP endpoints are reached on.
	browsers  Browsers
	cdpOrigin string
	// edgeOrigin is the edge's public origin, where a live view's viewer page is served
	// (#1026).
	edgeOrigin string
	// contexts is an application's browser contexts, nil where none are kept, and
	// keepAlives their keep-alives (#1032), nil where none are configured.
	contexts   Contexts
	keepAlives KeepAlives
	// events is an application's events (#1028), and audit its audit (#1029), each nil
	// where the edge takes no application's key.
	events Events
	audit  Audit
	// push is web push's keys and subscriptions (#519), nil where push is off.
	push Push
	now  func() time.Time
	// cursors seals the list's cursors under a key this process drew.
	cursors cipher.AEAD
	// stats is the statistics' one read of each window, shared by every caller.
	stats *sharedStats
	// before is the statistics' one read of the window before each window, shared as stats
	// is, and asked for only by a request that compares.
	before *sharedBefore
	counts *sharedCounts
	// seriesAsks bounds how often one person reads jobs' series, each a decode of up to
	// lease.MaxUsageSeriesBytes.
	seriesAsks perPerson
	// trendsAsks bounds how often one person asks for trends, apart from the statistics.
	trendsAsks perPerson
	// hostAsks bounds how often one person asks for a repository's host choices (#519).
	hostAsks perPerson
	// logs is jobs' logs (#534), nil where the edge reads none.
	logs *jobLogs
	// terminals decides jobs' terminals (#533), nil where no tier offers one, and
	// terminalAsks bounds a person's preflights.
	terminals    JobTerminals
	terminalAsks perPerson
	// wsTerminals decides workspaces' terminals' preflight, nil where none is offered, and
	// wsTerminalAsks bounds a person's preflights.
	wsTerminals    WorkspaceTerminals
	wsTerminalAsks perPerson
	wsTerminalsAll perPerson
	// wsTerminalHourAsks bounds a person's preflights an hour, so no one person spends the deployment's.
	wsTerminalHourAsks perPerson
	// wsTerminalsHour bounds the deployment's preflights an hour, for GitHub's hourly allowance.
	wsTerminalsHour perPerson
	// alerts is the deployment's alert rules (#537), nil where it names none.
	alerts *alertsReader
	// fleet is the deployment's fleet and who sees it (#519 phase 5), nil where nobody does.
	fleet *fleetAccess
	// rightsize makes the jobs' rightsizing (#519 phase 5), nil where the edge makes none, and
	// rightsizes is its reports' shared read.
	rightsize     Rightsizer
	rightsizes    *sharedRead[RightsizeReport]
	ownRightsizes *ownReports
}

// Option configures the API.
type Option func(*API)

// WithBrowsers serves an application's browser sessions from b, whose CDP endpoints
// are reached on origin, the edge's public origin (https becomes wss, http ws).
func WithBrowsers(b Browsers, origin string) Option {
	return func(a *API) {
		a.browsers = b
		a.edgeOrigin = origin
		a.cdpOrigin = strings.Replace(strings.Replace(origin, "https://", "wss://", 1), "http://", "ws://", 1)
	}
}

// WithSchedules serves a person's own schedules from s (#1321).
func WithSchedules(s Schedules) Option {
	return func(a *API) { a.schedules = NewScheduleOps(s, a.now) }
}

// WithKeepAlives serves a context's keep-alive from k (#1032).
func WithKeepAlives(k KeepAlives) Option {
	return func(a *API) { a.keepAlives = k }
}

// WithContexts serves an application's browser contexts from c.
func WithContexts(c Contexts) Option {
	return func(a *API) { a.contexts = c }
}

// WithPreviews says each workspace's preview URLs in its answers (ADR-040): previews is the
// edge's own rule for which of its ports a browser may open, and where. Without it a
// workspace names none, as an edge that serves no previews offers none.
func WithPreviews(previews func(workspace.Workspace) []PreviewURL) Option {
	return func(a *API) { a.workspaces.previews = previews }
}

// New is the API over jobs, a person's own workspaces when ws is not nil,
// workspace secrets when secrets is not nil, and applications when apps is not
// nil, on clock now.
func New(jobs Jobs, ws Workspaces, secrets Secrets, apps Applications, now func() time.Time, opts ...Option,
) (*API, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("api: draw the cursor key: %w", err)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("api: the cursor key: %w", err)
	}

	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("api: the cursor key: %w", err)
	}

	a := &API{jobs: jobs, workspaces: NewWorkspaceOps(ws), secrets: NewSecretOps(secrets, now), applications: apps,
		now: now, cursors: aead, schedules: NewScheduleOps(nil, now), stats: newSharedStats(now), before: newSharedBefore(now),
		counts: newSharedCounts(now), seriesAsks: perPerson{now: now, span: time.Minute, limit: seriesPerMinute},
		trendsAsks: perPerson{now: now, span: time.Minute, limit: trendsPerMinute}, hostAsks: newHostAsks(now)}
	for _, opt := range opts {
		opt(a)
	}

	return a, nil
}

// Workspaces is the operations on a person's own workspaces, which MCP's tools
// call too.
func (a *API) Workspaces() *WorkspaceOps { return a.workspaces }

// Schedules is the operations on a person's own schedules (#1321), which MCP's tools call
// too.
func (a *API) Schedules() *ScheduleOps { return a.schedules }

// refuseTokenJobs is a billet-minted token on a jobs route: it was approved for a
// person's workspaces, and a job is read by what a person may see, which only a
// session or an issuer's token carries.
var refuseTokenJobs = &Refusal{http.StatusForbidden, CodeForbidden,
	"this token was approved for workspaces; jobs are read with a session or an issuer's token"}

// ServeHTTP serves a request the edge authenticated. One the edge did not, with
// no grant in its context, is refused: nothing here is anonymous.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	grant, ok := webauth.GrantFrom(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, CodeUnauthenticated, "this request was not authenticated")

		return
	}

	mux := http.NewServeMux()
	a.routes(grant, mux.HandleFunc)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		WriteError(w, http.StatusNotFound, CodeNotFound, apiwire.NoSuchRoute)
	})

	mux.ServeHTTP(w, r)
}

// routes mounts every route the API serves, for grant, through handle: the one list of them,
// which a test holds the API's document to.
func (a *API) routes(grant *webauth.Grant, handle func(string, func(http.ResponseWriter, *http.Request))) {
	// A PERSON'S ROUTES REFUSE AN APPLICATION, which is nobody: it reads what it may
	// do at GET /api/v1/application.
	person := func(next func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			if grant.IsApplication() {
				a.writeRefusal(w, refuseApplicationOnPerson)

				return
			}
			next(w, r)
		}
	}
	handle("GET /api/v1/session", person(func(w http.ResponseWriter, _ *http.Request) {
		a.session(w, grant)
	}))
	jobs := func(next func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
		return person(func(w http.ResponseWriter, r *http.Request) {
			if grant.IsToken() {
				a.writeRefusal(w, refuseTokenJobs)

				return
			}
			next(w, r)
		})
	}
	handle("GET /api/v1/jobs", jobs(func(w http.ResponseWriter, r *http.Request) { a.listJobs(w, r, grant) }))
	handle("GET /api/v1/jobs/stats", jobs(func(w http.ResponseWriter, r *http.Request) { a.jobStats(w, r, grant) }))
	handle("GET /api/v1/jobs/counts", jobs(func(w http.ResponseWriter, r *http.Request) { a.jobCounts(w, r, grant) }))
	handle("GET /api/v1/jobs/trends", jobs(func(w http.ResponseWriter, r *http.Request) { a.jobTrends(w, r, grant) }))
	handle("GET /api/v1/jobs/energy", jobs(func(w http.ResponseWriter, r *http.Request) { a.jobEnergy(w, r, grant) }))
	handle("GET /api/v1/jobs/caches", jobs(func(w http.ResponseWriter, r *http.Request) { a.jobCaches(w, r, grant) }))
	handle("GET /api/v1/jobs/rightsize", jobs(func(w http.ResponseWriter, r *http.Request) { a.jobRightsize(w, r, grant) }))
	handle("GET /api/v1/jobs/{lease}/usage", jobs(func(w http.ResponseWriter, r *http.Request) {
		a.jobUsage(w, r, grant, r.PathValue("lease"))
	}))
	handle("GET /api/v1/jobs/{lease}/logs", jobs(func(w http.ResponseWriter, r *http.Request) {
		a.jobLog(w, r, grant, r.PathValue("lease"))
	}))
	handle("GET /api/v1/jobs/{lease}/logs/lines", jobs(func(w http.ResponseWriter, r *http.Request) {
		a.jobLogLines(w, r, grant, r.PathValue("lease"))
	}))
	handle("GET /api/v1/logs/search", jobs(func(w http.ResponseWriter, r *http.Request) { a.logSearch(w, r, grant) }))
	handle("GET /api/v1/jobs/{lease}/terminal", jobs(func(w http.ResponseWriter, r *http.Request) {
		a.jobTerminal(w, r, grant, r.PathValue("lease"))
	}))
	handle("GET /api/v1/alerts", jobs(func(w http.ResponseWriter, r *http.Request) { a.alertsRead(w, r, grant) }))
	handle("GET /api/v1/fleet", jobs(func(w http.ResponseWriter, r *http.Request) { a.fleetRead(w, r, grant) }))
	handle("GET /api/v1/jobs/{lease}", jobs(func(w http.ResponseWriter, r *http.Request) {
		a.job(w, r, grant, r.PathValue("lease"))
	}))
	handle("GET /api/v1/runs/{run}", jobs(func(w http.ResponseWriter, r *http.Request) {
		a.runJobs(w, r, grant, r.PathValue("run"))
	}))

	on := func(h func(http.ResponseWriter, *http.Request, *webauth.Grant)) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) { h(w, r, grant) }
	}
	ops := a.workspaces
	handle("GET /api/v1/workspaces", person(on(a.listWorkspaces)))
	handle("POST /api/v1/workspaces", person(on(a.createWorkspace)))
	handle("GET /api/v1/workspaces/{id}", person(on(a.getWorkspace)))
	handle("DELETE /api/v1/workspaces/{id}", person(on(a.removeWorkspace)))
	handle("POST /api/v1/workspaces/{id}/fork", person(on(a.forkWorkspace)))
	handle("POST /api/v1/workspaces/{id}/suspend", person(on(a.suspendWorkspace)))
	handle("POST /api/v1/workspaces/{id}/resume", person(on(a.requestWorkspace(ops.Resume))))
	handle("POST /api/v1/workspaces/{id}/recover", person(on(a.recoverWorkspace)))
	handle("GET /api/v1/workspaces/{id}/terminal", person(on(a.workspaceTerminal)))
	handle("POST /api/v1/workspaces/{id}/agent/start", person(on(a.startAgent)))
	handle("POST /api/v1/workspaces/{id}/agent/task", person(on(a.giveTask)))
	handle("POST /api/v1/workspaces/{id}/tasks/{task}/confirm", person(on(a.confirmTask)))
	handle("POST /api/v1/workspaces/{id}/tasks/{task}/discard", person(on(a.discardTask)))
	handle("PUT /api/v1/workspaces/{id}/shares", person(on(a.shareWorkspace)))
	handle("DELETE /api/v1/workspaces/{id}/shares", person(on(a.unshareWorkspace)))
	handle("GET /api/v1/workspace-hosts", person(on(a.workspaceHosts)))
	handle("GET /api/v1/push/key", person(on(a.pushKey)))
	handle("GET /api/v1/push/subscriptions", person(on(a.listPushDevices)))
	handle("POST /api/v1/push/subscriptions", person(on(a.subscribePush)))
	handle("DELETE /api/v1/push/subscriptions/{id}", person(on(a.removePush)))
	handle("POST /api/v1/homes/{org}/removal", person(on(a.requestHomeRemoval)))
	handle("GET /api/v1/homes/{org}/removal", person(on(a.getHomeRemoval)))
	handle("POST /api/v1/golden-requests", person(on(a.requestGolden)))
	handle("GET /api/v1/golden-requests", person(on(a.listGoldenRequests)))
	handle("GET /api/v1/golden-requests/{id}", person(on(a.getGoldenRequest)))
	handle("DELETE /api/v1/golden-requests/{id}", person(on(a.cancelGoldenRequest)))
	handle("GET /api/v1/schedules", person(on(a.listSchedules)))
	handle("POST /api/v1/schedules", person(on(a.createSchedule)))
	handle("GET /api/v1/schedules/{id}", person(on(a.getSchedule)))
	handle("PATCH /api/v1/schedules/{id}", person(on(a.editSchedule)))
	handle("DELETE /api/v1/schedules/{id}", person(on(a.deleteSchedule)))
	handle("POST /api/v1/schedules/{id}/run", person(on(a.runScheduleNow)))
	handle("GET /api/v1/schedules/{id}/runs", person(on(a.listScheduleRuns)))
	handle("GET /api/v1/schedules/{id}/runs/{run}", person(on(a.getScheduleRun)))
	handle("GET /api/v1/secrets", person(on(a.secretRoute(a.listSecrets))))
	handle("POST /api/v1/secrets", person(on(a.secretRoute(a.declareSecret))))
	handle("GET /api/v1/secrets/{id}", person(on(a.secretRoute(a.getSecret))))
	handle("DELETE /api/v1/secrets/{id}", person(on(a.secretRoute(a.removeSecret))))
	handle("PUT /api/v1/secrets/{id}/value", person(on(a.secretRoute(a.setSecretValue))))
	handle("PUT /api/v1/secrets/{id}/repositories", person(on(a.secretRoute(a.setSecretRepositories))))
	handle("GET /api/v1/application", on(a.application))
	handle("PUT /api/v1/application/embed-origins", on(a.setEmbedOrigins))
	handle("POST /api/v1/browser/sessions", on(a.browserRoute(a.startBrowserSession)))
	handle("GET /api/v1/browser/sessions", on(a.browserRoute(a.listBrowserSessions)))
	handle("GET /api/v1/browser/sessions/{id}", on(a.browserRoute(a.getBrowserSession)))
	handle("POST /api/v1/browser/sessions/{id}/release", on(a.browserRoute(a.releaseBrowserSession)))
	handle("POST /api/v1/browser/sessions/{id}/live-view", on(a.liveViewRoute(a.mintLiveView)))
	handle("DELETE /api/v1/browser/live-views/{id}", on(a.liveViewRoute(a.revokeLiveView)))
	handle("POST /api/v1/browser/contexts", on(a.contextRoute(a.createBrowserContext)))
	handle("PUT /api/v1/browser/contexts/{id}/keep-alive", on(a.keepAliveRoute(a.setKeepAlive)))
	handle("GET /api/v1/browser/contexts/{id}/keep-alive", on(a.keepAliveRoute(a.getKeepAlive)))
	handle("DELETE /api/v1/browser/contexts/{id}/keep-alive", on(a.keepAliveRoute(a.clearKeepAlive)))
	handle("GET /api/v1/browser/contexts", on(a.contextRoute(a.findBrowserContext)))
	handle("GET /api/v1/browser/contexts/{id}", on(a.contextRoute(a.getBrowserContext)))
	handle("GET /api/v1/browser/contexts/{id}/runs", on(a.contextRoute(a.listBrowserContextRuns)))
	handle("GET /api/v1/browser/contexts/relogins", on(a.contextRoute(a.browserContextRelogins)))
	handle("PATCH /api/v1/browser/contexts/{id}", on(a.contextRoute(a.updateBrowserContext)))
	handle("DELETE /api/v1/browser/contexts/{id}/egress", on(a.contextRoute(a.clearBrowserContextEgress)))
	handle("DELETE /api/v1/browser/contexts/{id}", on(a.contextRoute(a.deleteBrowserContext)))
	handle("GET /api/v1/events", on(a.listEvents))
	handle("GET /api/v1/audit", on(a.listAudit))
}

// SessionResponse is who a request is for and what they may see.
type SessionResponse struct {
	// Kind is how they were authenticated: github or oidc.
	Kind SessionKind `json:"kind"`
	// Issuer is "github", or the issuer's identifier.
	Issuer      string `json:"issuer"`
	Subject     string `json:"subject"`
	DisplayName string `json:"display_name"`
	// SessionID names the session to its holder and to an operator; empty for a
	// bearer token, which has none.
	SessionID string `json:"session_id"`
	// ExpiresAt is when the authentication ends, RFC 3339.
	ExpiresAt string `json:"expires_at"`
	// GitHubLogin and GitHubID are the GitHub person the request counts as: a
	// GitHub person themselves, or the account an issuer's subject linked
	// (ADR-036). Absent for anybody else.
	GitHubLogin string `json:"github_login,omitempty"`
	GitHubID    int64  `json:"github_id,omitempty"`
	// Linked says an issuer's subject counts as GitHubLogin through a link.
	Linked bool `json:"linked"`
	// Scope is what they may see now, which a recheck can narrow.
	Scope ScopeResponse `json:"scope"`
	// Fleet says they see the deployment's fleet (server.edge.fleet.viewers, or org_admins as
	// GitHub said; false when it could not say).
	Fleet bool `json:"fleet"`
}

// ScopeResponse is the organisations seen whole and the single repositories
// seen, each lower-cased.
type ScopeResponse struct {
	Owners       []string `json:"owners"`
	Repositories []string `json:"repositories"`
	// Unresolved is those of them GitHub has given no id for (#1996): an identity provider's names
	// whose lookup has not been answered within the time an answer is believed. Lists and figures may
	// leave out jobs of them until GitHub answers (another binding, an owner granted whole, may still
	// admit some), and a job of them no other binding admits answers that it could not be told. Never
	// null; empty for a sign-in with GitHub, whose every name comes with its id.
	Unresolved []string `json:"unresolved" nullable:"false"`
}

// SessionKind is how a person was signed in (webauth's KindGitHub and KindOIDC, which a test holds these to):
// a person's routes refuse an application, so the session is never one.
type SessionKind string

// How a person was signed in.
const (
	SessionGitHub SessionKind = "github"
	SessionOIDC   SessionKind = "oidc"
)

func (a *API) session(w http.ResponseWriter, g *webauth.Grant) {
	scope := g.Scope()
	p := g.Principal

	out := SessionResponse{Kind: SessionKind(p.Kind), Issuer: p.Issuer, Subject: p.Subject,
		DisplayName: p.DisplayName, SessionID: p.SessionID, ExpiresAt: g.ExpiresAt.UTC().Format(time.RFC3339),
		Scope: ScopeResponse{Owners: scope.Owners(), Repositories: scope.Repositories(),
			Unresolved: scope.UnresolvedNames()}, Fleet: a.seesFleet(g)}
	if id, ok := p.GitHubID(); ok {
		out.GitHubID = id
		out.GitHubLogin, _ = p.GitHubLogin()
		out.Linked = p.Kind == webauth.KindOIDC
	}

	WriteJSON(w, http.StatusOK, out)
}
