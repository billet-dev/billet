// Package apiwire is the bodies of the API's workspace routes (#517), as both ends
// read them: the control plane's API, which answers with them, and billet's own
// command line, which reads them without linking the server, its ledger or its
// drivers. A leaf: the standard library alone.
package apiwire

// ErrorCode is the one word a refusal's program reads (#1328): a closed set, every code the API answers
// with, so its document names them and its tests refuse another.
type ErrorCode string

// The codes every route may answer with.
const (
	CodeBadRequest      ErrorCode = "bad_request"
	CodeUnauthenticated ErrorCode = "unauthenticated"
	CodeSignInAgain     ErrorCode = "sign_in_again"
	CodeForbidden       ErrorCode = "forbidden"
	CodeNotFound        ErrorCode = "not_found"
	CodeTooManySessions ErrorCode = "too_many_sessions"
	CodeUnavailable     ErrorCode = "unavailable"
	// CodeAccessUntold is a 503 that says whether the caller may see what they asked could not be
	// told (an organisation's ownership GitHub did not answer), so a client shows them nothing it
	// showed before, unlike a read that failed.
	CodeAccessUntold     ErrorCode = "access_untold"
	CodeMethodNotAllowed ErrorCode = "method_not_allowed"
	CodeTooManyRequests  ErrorCode = "too_many_requests"
	// CodeInternal is an answer that could not be encoded.
	CodeInternal ErrorCode = "internal"
	// CodeQuotaExceeded is a request an application's or an owner's quota refused (#1025, #1321):
	// the refusal's quota member names which.
	CodeQuotaExceeded ErrorCode = "quota_exceeded"
	// CodeAllowedHostsUnreadable is a session or a context held to a list of allowed hosts the
	// ledger holds and billet did not write (#1031), answered 503; CodeAllowedHostsConflict one
	// refused because its lists cannot be narrowed together, answered 409.
	CodeAllowedHostsUnreadable ErrorCode = "allowed_hosts_unreadable"
	CodeAllowedHostsConflict   ErrorCode = "allowed_hosts_conflict"
	// CodeEgressUnavailable is a strict context's session no host at its pinned address could run
	// (#1565), answered 409 naming the pin and how to clear it.
	CodeEgressUnavailable ErrorCode = "egress_unavailable"
	// CodeContextNotReady is a session asked of a context whose save is in flight (#1023),
	// answered 409 with a Retry-After; CodeContextExists a context asked by an external id one
	// already has, and CodeContextLocked one a persisting session holds.
	CodeContextNotReady ErrorCode = "context_not_ready"
	CodeContextExists   ErrorCode = "context_exists"
	CodeContextLocked   ErrorCode = "context_locked"
	// CodeKeepAliveSession is a request of a keep-alive's session, answered 409.
	CodeKeepAliveSession ErrorCode = "keep_alive_session"
)

// The codes only the workspace routes answer with, beside the API's own.
const (
	CodeConflict   ErrorCode = "conflict"
	CodeNotOffered ErrorCode = "not_offered"
	// CodeUnsavedWork is a removal refused because its checkout holds work that is nowhere
	// else, and CodeCheckoutUnread one refused because what it holds could not be read: the
	// two refusals a removal with discard is the way past, which a client tells apart from
	// every other conflict or could-not-tell by these words.
	CodeUnsavedWork    ErrorCode = "unsaved_work"
	CodeCheckoutUnread ErrorCode = "checkout_unread"
	// CodeHostFull, CodeHostNoGolden and CodeHostUnavailable are a create refused on the host it
	// asked for (#519), a closed set: a host that could run the workspace's golden with no room
	// for it now; one that runs workspaces and cannot restore this golden; and every other host,
	// a name that is none among them, so a refusal says nothing the host choices do not show.
	CodeHostFull        ErrorCode = "host_full"
	CodeHostNoGolden    ErrorCode = "host_no_golden"
	CodeHostUnavailable ErrorCode = "host_unavailable"
)

// QuotaName is the quota a refusal answered 429 quota_exceeded names (#1328): an application's (#1025) or
// an owner's schedules' (#1321), a closed set whose values are their packages' own. A scheduled run its
// owner's concurrent or daily quota refuses is not a refusal but a run ended for that reason.
type QuotaName string

// The quotas by name.
const (
	QuotaContexts           QuotaName = "contexts"
	QuotaConcurrentSessions QuotaName = "concurrent_sessions"
	QuotaSessionsPerMinute  QuotaName = "sessions_per_minute"
	QuotaEmbedOriginChanges QuotaName = "embed_origin_changes"
	QuotaSchedules          QuotaName = "schedules"
	QuotaRunsNow            QuotaName = "runs_now"
)

// NoSuchRoute is the API's words for a path it serves nothing at: a client tells
// an edge that offers no route for what it asked (an edge from before attach) from
// a workspace that does not exist by these words and its 404.
const NoSuchRoute = "no such route"

// WorkspaceResponse is a workspace as its owner is shown it. Every empty string is
// "not recorded"; the times are the ledger's, RFC 3339 in UTC. Where it runs (its
// host, its volume, its compute leases) is the operator's and is not shown.
type WorkspaceResponse struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Repository is owner/name, and Organisation its owner.
	Repository   string `json:"repository"`
	Organisation string `json:"organisation"`
	// Owner is the owner's GitHub login when the workspace was created.
	Owner string `json:"owner"`
	// Golden is the golden snapshot it was restored from.
	Golden string `json:"golden"`
	// State is creating, running, suspending, suspended, resuming, destroying,
	// destroyed, failed or needs_recovery, or store_lost for one whose destroy ended
	// without discarding its checkout, because an operator acknowledged its store lost
	// (#1085): it is never shown destroyed.
	State WorkspaceState `json:"state"`
	// Storage says what a destroyed workspace's checkout was settled on: discarded, none
	// ever made, or the discard not performed because its store was acknowledged lost;
	// empty for one not destroyed, or destroyed before it was recorded.
	Storage string `json:"storage"`
	// Request is an explicit request not yet carried out: suspend, resume, destroy, recover
	// or empty; RequestedBy and RequestedAt say who asked and when.
	Request     WorkspaceRequest `json:"request"`
	RequestedBy string           `json:"requested_by"`
	RequestedAt string           `json:"requested_at"`
	// Branch is the branch a fork was given, and ForkedFrom the workspace it was
	// forked from.
	Branch     string `json:"branch"`
	ForkedFrom string `json:"forked_from"`
	// Recovery says why a workspace needs recovery, which its owner's or an operator's recovery, or a
	// removal, ends.
	Recovery string `json:"recovery"`
	// StartWaiting is why its create's start, sent and its answer lost, is held while its VMM runs
	// (#1428), or what its resume waits for, as its host keeps answering it not attempted
	// (no room for its scratch, a host draining), once it has waited ten minutes (#1687's
	// follow-up): asked again less often, never given up. Empty unless it is creating or resuming
	// now.
	StartWaiting string `json:"start_waiting,omitempty"`
	// StartWaitingSince is when the wait StartWaiting names began: the hold of a create's start, or
	// its host's first not attempting a resume.
	StartWaitingSince string `json:"start_waiting_since,omitempty"`
	// EgressClosed is that its node closed it because it cannot serve its network rules (#1484), in
	// words: it reaches nothing until its node can serve them again, and is not ended for it. Empty
	// unless it is running on the VMM its node said so of.
	EgressClosed string `json:"egress_closed,omitempty"`
	// EgressClosedSince is when its node first said so of that VMM.
	EgressClosedSince string `json:"egress_closed_since,omitempty"`
	// TokenRefusal says why its running VMM has no repository token, so a push from it
	// fails: GitHub refused its owner, or nothing can prove them (#1001). Empty when none
	// was refused.
	TokenRefusal string `json:"token_refusal"`
	// SecretsRefusal says why its running VMM holds none of its secrets, so its
	// application finds them missing: its golden predates the receiver, naming the golden
	// to rebuild, or together they are past what a workspace receives (#1008). Empty when
	// a set was applied or none was sent.
	SecretsRefusal string `json:"secrets_refusal"`
	// HomePersistRefusal says why its home persists none of the directories the
	// deployment's homes keep (server.workspaces.homes.persist), so a tool's sign-in in it
	// stays in it: its node, or its golden, naming the golden to rebuild, predates them
	// (#1339). Empty is no refusal recorded: its start named them to a guest that reads
	// them, none are kept, or its start's answer was lost and asked again. It is never
	// evidence that each was linked, which is its guest's word, in its own log.
	HomePersistRefusal string `json:"home_persist_refusal"`
	// RemovalRefusal says why the last removal asked without discard was refused when it
	// was carried out: its checkout held work that is nowhere else, or could not be read
	// with its writes held, or it was not running (#1039), or what it last wrote to its
	// owner's home could not be written back (#1182). The workspace runs on. Empty
	// when none was refused, or a removal was asked since.
	RemovalRefusal string `json:"removal_refusal"`
	// SuspendRefusal says why its last suspend was answered without being carried out (#1430), in
	// its owner's words; empty for none since a suspend was last asked.
	SuspendRefusal string `json:"suspend_refusal"`
	// RemovalGuarded says the removal Request names is carried out only once its guest,
	// its checkout's writes held, reports nothing unsaved, and is refused otherwise
	// (#1039). False for a removal asked with discard, or of a workspace with nothing to
	// lose.
	RemovalGuarded bool `json:"removal_guarded"`
	// SuspendEndHolders says the suspend Request names ends the processes holding its owner's home
	// rather than be refused for them (#514 (d)). False beside any other request.
	SuspendEndHolders bool `json:"suspend_end_holders"`
	// SuspendHolders are the processes holding its owner's home its last suspension was refused
	// for, and SuspendEnded those its last suspension ended at its owner's asking, whether it was
	// then carried out or undone (#514 (d)): THE GUEST'S WORDS, as it named them, null for none.
	SuspendHolders *WorkspaceHolders `json:"suspend_holders"`
	SuspendEnded   *WorkspaceHolders `json:"suspend_ended"`
	// RecoveredAt is when its last recovery was begun (#1688), empty for one never recovered: one
	// started again from a current golden on its old checkout, its process memory, its old system
	// disk and its suspensions given up, and, restored from the base golden, its repository's
	// setup not run over the checkout it kept.
	RecoveredAt string `json:"recovered_at,omitempty"`
	// Ref is the ref its checkout was asked to be cloned at, empty for the repository's
	// default branch; Clone is what became of that clone (pending, cloned or refused,
	// empty when none was asked, as for a fork), and CloneRefusal why a refused one was,
	// labelled where it is the guest's word (#1150).
	Ref          string     `json:"ref"`
	Clone        CloneState `json:"clone"`
	CloneRefusal string     `json:"clone_refusal"`
	// Conversation is the conversation billet asked its agent to start on, a UUID, and
	// ConversationResumed whether that was a resume of one an earlier workspace held
	// (#1037): what billet asked, not a proof the agent did it, since the conversation is
	// in its owner's home, which billet never reads. Empty for a workspace from before.
	Conversation        string `json:"conversation"`
	ConversationResumed bool   `json:"conversation_resumed"`
	// ConversationInHome says a launch or fork of it carried its owner's home beside its
	// conversation, so its agent kept the conversation there and a create may resume it
	// once it is removed; false, that was never proved, and a conversation on its own
	// disk ends with it.
	ConversationInHome bool `json:"conversation_in_home"`
	// CheckoutBranch is the branch its guest said its checkout was on when its removal
	// read it: THE GUEST'S CLAIM, and what `resume` of its conversation is cloned at unless
	// the create names a ref. Empty for none claimed.
	CheckoutBranch string `json:"checkout_branch"`
	// HomeUnsettled is why its last stop did not write its owner's home back, in words, empty
	// when it did or nothing was asked (#1316): the home may lack its guest's latest writes,
	// its agent's conversation among them, and a resume of that conversation says so.
	HomeUnsettled string `json:"home_unsettled"`
	// IdleWarnedAt is when its owner was warned it had been idle; a suspension is
	// recommended, and nothing is stopped.
	IdleWarnedAt string `json:"idle_warned_at"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
	DestroyedAt  string `json:"destroyed_at"`
	// Role is what the asker reaches it as (#1322): owner, or viewer or collaborator for
	// a person it is shared with.
	Role WorkspaceRole `json:"role"`
	// Shares is who its owner shares it with, shown to its owner alone; a person it is
	// shared with sees only their own Role.
	Shares []WorkspaceShare `json:"shares,omitempty"`
	// Agent is what its coding agent is doing, AS ITS GUEST REPORTS IT (#1324), read when
	// one workspace is shown and it runs; absent from a list and for a workspace that does
	// not run.
	Agent *AgentState `json:"agent,omitempty"`
	// GoldenBase says it was restored from the deployment's base golden (#1588), its
	// repository having no golden of its own: it cloned its repository and runs its setup in
	// its own guest. Never a fork's, which is its source's copy and runs no setup.
	GoldenBase bool `json:"golden_base,omitempty"`
	// Setup is what became of its repository's setup, AS ITS GUEST REPORTS IT (#1588), read
	// when one workspace from the base golden is shown and it runs; absent otherwise. Present
	// beside no golden_base, the golden it started from could not be read, so whether it is
	// the base's is not told, and this says what its guest says of it.
	Setup *SetupState `json:"setup,omitempty"`
	// Stack is what became of its application's stack, AS ITS GUEST REPORTS IT (#518), read
	// when one workspace from an application's golden is shown and it runs; absent otherwise.
	Stack *StackState `json:"stack,omitempty"`
	// HomeStorage is whether its owner's home answers, AS ITS GUEST REPORTS IT (#1158), read
	// when one workspace is shown to its owner and it runs; absent otherwise, and for one with no
	// CephFS home mounted.
	HomeStorage *HomeStorageState `json:"home_storage,omitempty"`
	// NewerGolden is its repository's newest golden when it is not the one this workspace was
	// restored from (#1588): a new workspace starts from it, and this one keeps what it was
	// restored from. Read when one workspace is shown; absent from a list, and when its golden
	// is its repository's newest or could not be read.
	NewerGolden *NewerGolden `json:"newer_golden,omitempty"`
	// GoldenRequest is, for a workspace restored from the deployment's base golden, its
	// repository's request for a first golden (#1588), or that one may be asked; read when one
	// workspace is shown, from the ledger alone, never naming who asked.
	GoldenRequest *RepositoryGoldenRequest `json:"golden_request,omitempty"`
	// WaitingTask is a task an MCP client asked for its agent, waiting for its owner to confirm
	// or discard it (#1623): shown when one workspace is shown, to its owner alone, and asked of
	// the agent only once the owner confirms it outside MCP.
	WaitingTask *WaitingTask `json:"waiting_task,omitempty"`
	// Previews is each of its preview ports' URL as a browser opens it (ADR-040): the ports
	// its recorded network names that server.workspaces.network still allows, the ones the
	// edge serves, on the edge's previews domain; none where the edge serves no previews or
	// its network does not read. A URL is where its preview would be, not that it answers:
	// a workspace that is not running serves none.
	Previews []PreviewURL `json:"previews" nullable:"false"`
}

// PreviewURL is one preview port's URL.
type PreviewURL struct {
	Port int    `json:"port"`
	URL  string `json:"url"`
}

// The words a setup's state is read in (#1588), beside the agent's: Read is SetupRead or
// SetupUnknown, Why one of the agent's AgentWhy words, ReportedBy AgentReportedByGuest.
const (
	SetupRead    AgentReading = "read"
	SetupUnknown AgentReading = "unknown"
)

// SetupState is what became of a workspace's repository's setup, as its guest reports it
// (#1588): State is not_asked, none_declared (its repository declares none, which leaves
// setup to the person or the agent), running, ran or failed; a failure's Reason is
// declaration_refused, checkout_unread, stack_failed, stack_unhealthy, warm_up_failed,
// start_failed, timed_out, not_started or stopped, and Step the service or step it stopped at
// (warm_up, start).
// Commit is the commit the setup read its declaration at, and Seconds how long it took or
// has taken. A setup that failed leaves the workspace running. Only a read the guest
// answered says any of them, and its warm-up's output is in its guest's journal.
type SetupState struct {
	Read       AgentReading  `json:"read"`
	Why        AgentWhy      `json:"why,omitempty"`
	ReportedBy AgentReporter `json:"reported_by"`
	State      SetupStatus   `json:"state,omitempty"`
	Reason     SetupReason   `json:"reason,omitempty"`
	Step       string        `json:"step,omitempty"`
	Commit     string        `json:"commit,omitempty"`
	Seconds    float64       `json:"seconds,omitempty"`
}

// The words a stack's state is read in (#518), beside the agent's: Read is StackRead or
// StackUnknown, Why one of the agent's AgentWhy words, ReportedBy AgentReportedByGuest.
const (
	StackRead    AgentReading = "read"
	StackUnknown AgentReading = "unknown"
)

// StackState is what became of a workspace's application's stack, as its guest reports it
// (#518): State is not_started (its start has not begun, or its image records no stack),
// starting, healthy, unhealthy, failed or timed_out; Services each declared service's state
// (healthy, unhealthy or starting); Undeclared the services of the project's containers no
// service declares; Seconds how long its start took and Began when it began, by the guest's
// clock. For a stack that did not come up healthy, Start is what became of the declaration's
// start command. A stack that failed leaves the workspace running. Only a read the guest
// answered says any of them.
type StackState struct {
	Read       AgentReading      `json:"read"`
	Why        AgentWhy          `json:"why,omitempty"`
	ReportedBy AgentReporter     `json:"reported_by"`
	State      string            `json:"state,omitempty"`
	Services   map[string]string `json:"services,omitempty"`
	Undeclared []string          `json:"undeclared,omitempty"`
	Seconds    float64           `json:"seconds,omitempty"`
	Began      string            `json:"began,omitempty"`
	Start      *StackStart       `json:"start,omitempty"`
}

// The words a home's storage is read in (#1158), beside the agent's: Read is HomeStorageRead or
// HomeStorageUnknown, Why one of the agent's AgentWhy words, ReportedBy AgentReportedByGuest.
const (
	HomeStorageRead    AgentReading = "read"
	HomeStorageUnknown AgentReading = "unknown"
)

// HomeStorageStatus is what a guest says of its owner's home's storage.
type HomeStorageStatus string

const (
	HomeStorageAnswering    HomeStorageStatus = "answering"
	HomeStorageNotAnswering HomeStorageStatus = "not_answering"
	HomeStorageReconnected  HomeStorageStatus = "reconnected"
)

// HomeStorageState is whether a workspace's owner's home answers, as its guest reports it
// (#1158): State is answering; not_answering, its storage gone since about At, so work that needs
// the home waits and goes on when it is back; or reconnected, back At after an outage it did not
// ride out, so the last seconds of work before the outage may be missing and a file its agent held
// open may fail, said until the agent is started again, the home is mounted afresh or a day has
// passed. At is by the guest's clock. Only a read the guest answered says any of them.
type HomeStorageState struct {
	Read       AgentReading      `json:"read"`
	Why        AgentWhy          `json:"why,omitempty"`
	ReportedBy AgentReporter     `json:"reported_by"`
	State      HomeStorageStatus `json:"state,omitempty"`
	At         string            `json:"at,omitempty"`
}

// StackStart is what became of a stack's start command (#518): systemd's result and how its
// main process ended, where its guest still could say; whether its start stopped it at its bound,
// could not prove it stopped, or left it running; and the last lines it wrote (at most 20, 4 KiB),
// the guest's word, which may say anything its command printed.
type StackStart struct {
	Result       string   `json:"result,omitempty"`
	Exit         string   `json:"exit,omitempty"`
	Stopped      bool     `json:"stopped,omitempty"`
	StopUnproved bool     `json:"stop_unproved,omitempty"`
	Running      bool     `json:"running,omitempty"`
	Output       []string `json:"output,omitempty"`
}

// The words an agent's state is read in (#1324): closed sets, so nothing a guest wrote
// reaches a reader. Each is a type of its own, so the API's document names its values and its tests
// refuse another (#1328).
type (
	// AgentReading is whether a read was answered.
	AgentReading string
	// AgentReporter is whose word a state is.
	AgentReporter string
	// AgentWhy is why a read is unknown.
	AgentWhy string
)

const (
	// AgentRead is a read the guest answered; AgentUnknown one it did not, or whose answer
	// could not be read, which says nothing of whether an agent runs.
	AgentRead    AgentReading = "read"
	AgentUnknown AgentReading = "unknown"

	// AgentReportedByGuest labels every state: the guest's word, never billet's judgement.
	AgentReportedByGuest AgentReporter = "guest"

	// Why a read is unknown.
	AgentWhyNotOffered  AgentWhy = "not_offered"  // this control plane serves no node wire to ask through
	AgentWhyNodeTooOld  AgentWhy = "node_too_old" // its node's billet does not ask an agent's state
	AgentWhyNoService   AgentWhy = "no_service"   // its guest serves no state: still starting, or its golden predates it
	AgentWhyStarting    AgentWhy = "starting"     // its guest is not yet proved running
	AgentWhyUnreachable AgentWhy = "unreachable"  // its node could not be reached, or did not answer in time
	AgentWhyUnreadable  AgentWhy = "unreadable"   // its guest's answer is not one billet reads
	AgentWhyBusy        AgentWhy = "busy"         // the control plane is asking as many guests as it asks at once
)

// The guest's own words for its agent (#1324), as internal/guestagentstate says them; a test in
// internal/app holds each set equal to the guest's, since this package imports nothing of billet's.
type (
	// AgentSession is whether the agent's session is up.
	AgentSession string
	// AgentActivity is what the agent's hooks last recorded.
	AgentActivity string
	// AgentEvent is the hook that recorded it.
	AgentEvent string
	// AgentExit is how an agent that ended ended.
	AgentExit string
)

const (
	AgentSessionUp         AgentSession = "up"
	AgentSessionDown       AgentSession = "down"
	AgentSessionUnknown    AgentSession = "unknown"
	AgentSessionRestarting AgentSession = "restarting"
	AgentSessionExited     AgentSession = "exited"

	AgentActivityNone     AgentActivity = "none"
	AgentActivityWorking  AgentActivity = "working"
	AgentActivityWaiting  AgentActivity = "waiting"
	AgentActivityFinished AgentActivity = "finished"
	AgentActivityUnknown  AgentActivity = "unknown"

	AgentEventUserPromptSubmit AgentEvent = "UserPromptSubmit"
	AgentEventNotification     AgentEvent = "Notification"
	AgentEventStop             AgentEvent = "Stop"
	AgentEventOther            AgentEvent = "other"

	AgentExitDeliberate AgentExit = "deliberate"
	AgentExitStopped    AgentExit = "stopped"
	AgentExitCrashed    AgentExit = "crashed"
	AgentExitUnknown    AgentExit = "unknown"
)

// AgentState is what a workspace's coding agent is doing, as its guest reports it: whether
// its session is up (up, down, unknown, or, as its guest's supervisor says (#1391),
// restarting after an unexpected end or exited for good), what its hooks last recorded
// (none, working, waiting, finished, unknown) with the hook's event (UserPromptSubmit,
// Notification, Stop, other) and when, by the guest's clock. Beside restarting and exited
// alone, Exit says how the agent ended (deliberate: it exited by its own choice, its owner's
// /exit among them; stopped: it was told to stop; crashed; unknown); Restarts is how many
// times in a row its supervisor has started it again (over the whole run, for a scheduled run's
// agent, #1464), at most 5, after which it is left exited, beside any session once it is one or more. Beside restarting, the state is none, or
// the finished of the agent that ended, never of the one started again. StartRequest is the
// last start of the agent its owner asked (#1462), by the identity its start's answer named,
// and StartOutcome what became of it: starting, started, ended (it ended as it started),
// not_started or unknown. Replaced says the attempt that runs replaced an earlier one of the
// same start, which ended as it began, and FinishedAttempt and FinishedAt a scheduled run's
// attempt whose agent recorded it finished before it ended and was started again, and when
// (#1464), or, once its owner gave the agent a task (#1623), the attempt that task replaced: the
// workspace's own task superseded. Only a read the guest answered says any of them.
type AgentState struct {
	Read         AgentReading      `json:"read"`
	Why          AgentWhy          `json:"why,omitempty"`
	ReportedBy   AgentReporter     `json:"reported_by"`
	Session      AgentSession      `json:"session,omitempty"`
	State        AgentActivity     `json:"state,omitempty"`
	Event        AgentEvent        `json:"event,omitempty"`
	At           string            `json:"at,omitempty"`
	Exit         AgentExit         `json:"exit,omitempty"`
	Restarts     int               `json:"restarts,omitempty"`
	StartRequest string            `json:"start_request,omitempty"`
	StartOutcome AgentStartOutcome `json:"start_outcome,omitempty"`

	Replaced        bool   `json:"replaced,omitempty"`
	FinishedAttempt string `json:"finished_attempt,omitempty"`
	FinishedAt      string `json:"finished_at,omitempty"`
}

// AgentStartOutcome is what became of an owner's start of a workspace's agent, as its guest reports
// it (#1462).
type AgentStartOutcome string

// The outcomes of a start.
const (
	AgentStartStarting   AgentStartOutcome = "starting"
	AgentStartStarted    AgentStartOutcome = "started"
	AgentStartEnded      AgentStartOutcome = "ended"
	AgentStartNotStarted AgentStartOutcome = "not_started"
	AgentStartUnknown    AgentStartOutcome = "unknown"
)

// StartAgentRequest is an owner's start of a workspace's coding agent (#1462), or a
// collaborator's of one shared with them: by default the start of an agent that has ended, on
// its conversation; with Restart, the end of a running one's session first, a hung agent's
// among them, and its start on the same conversation. With NewConversation, its owner's alone
// (#1526), the agent begins a new conversation billet chooses and records as the workspace's,
// and the one it held stays resumable by a create (resume); a running agent's is asked with
// Restart. A body is optional.
type StartAgentRequest struct {
	Restart         bool `json:"restart,omitempty"`
	NewConversation bool `json:"new_conversation,omitempty"`
}

// StartAgentResponse is a start its workspace's guest accepted: Request is the identity it is
// carried out under, which the workspace's agent shows beside what became of it
// (agent.start_request and agent.start_outcome on GET /api/v1/workspaces/{id}).
type StartAgentResponse struct {
	Workspace string `json:"workspace"`
	Restart   bool   `json:"restart"`
	// NewConversation says the start begins a new conversation (#1526), which the workspace's
	// show names as its conversation.
	NewConversation bool   `json:"new_conversation,omitempty"`
	Request         string `json:"request"`
}

// GiveTaskRequest is a workspace's owner's task for its running agent (#1623): Prompt is asked
// as its conversation's next turn, at most 8 KiB of printable text; PermissionMode is how the
// agent asks for a tool's permission on that start, auto (the default), acceptEdits or
// bypassPermissions; and Interrupt ends a session whose agent says it is working, which is
// otherwise refused. An agent that crashes while on the task is started again on its
// conversation as any is, and is not told to go on with it.
type GiveTaskRequest struct {
	Prompt         string    `json:"prompt"`
	PermissionMode AskedMode `json:"permission_mode,omitempty"`
	Interrupt      bool      `json:"interrupt,omitempty"`
}

// GiveTaskResponse is a task its workspace's guest accepted: Request is the identity its start
// is carried out under, which the workspace's agent shows beside what became of it
// (agent.start_request and agent.start_outcome), and PermissionMode the mode it runs in.
type GiveTaskResponse struct {
	Workspace      string       `json:"workspace"`
	Request        string       `json:"request"`
	PermissionMode SettableMode `json:"permission_mode"`
	Interrupt      bool         `json:"interrupt"`
}

// WaitingTask is a task an MCP client asked for a workspace's agent, not yet asked of it (#1623):
// its words, the name the client gave itself (its own claim, never verified), when it asked, and
// whether it waits for its owner or is being delivered. A workspace shows a task only while it is
// waiting or delivering; once it ends (delivered, discarded, refused or unknown) the member is absent,
// and a discard's answer is the one place an ended state is seen. A task its owner confirms on a creating
// workspace rides its first launch and is continued after a crash; one confirmed on a running
// workspace is its agent's next turn, and is not.
type WaitingTask struct {
	ID             string     `json:"id"`
	Prompt         string     `json:"prompt"`
	PermissionMode ClientMode `json:"permission_mode"`
	AskedBy        string     `json:"asked_by"`
	AskedAt        string     `json:"asked_at"`
	State          TaskState  `json:"state"`
}

// ConfirmTaskRequest is its owner's confirmation of a waiting task: Interrupt ends a session
// whose agent says it is working, as a task given directly may (GiveTaskRequest). A body is
// optional.
type ConfirmTaskRequest struct {
	Interrupt bool `json:"interrupt,omitempty"`
}

// ConfirmTaskResponse is a confirmed task: Rode says it rides its creating workspace's first
// launch, which asks it; otherwise Request is the start its running workspace's guest accepted it
// under, which the workspace's agent shows beside what became of it.
type ConfirmTaskResponse struct {
	Workspace      string     `json:"workspace"`
	Task           string     `json:"task"`
	Rode           bool       `json:"rode"`
	Request        string     `json:"request"`
	PermissionMode ClientMode `json:"permission_mode"`
}

// AskedMode is the mode a request asks an agent in: a SettableMode, or empty for auto.
type AskedMode string

// The modes a request may ask.
const (
	AskedDefault     AskedMode = ""
	AskedAcceptEdits AskedMode = "acceptEdits"
	AskedAuto        AskedMode = "auto"
	AskedBypass      AskedMode = "bypassPermissions"
)

// ClientMode is the mode a task an MCP client asked runs in: auto or acceptEdits, never bypassPermissions,
// which only a workspace's owner names by their own hand (internal/alloc's check, which a test holds this
// set to).
type ClientMode string

// The modes a client's task runs in.
const (
	ClientAuto        ClientMode = "auto"
	ClientAcceptEdits ClientMode = "acceptEdits"
)

// WorkspaceList is one person's workspaces: their own, or those shared with them.
type WorkspaceList struct {
	Workspaces []WorkspaceResponse `json:"workspaces"`
}

// The grantees a share names (#1322).
const (
	// GranteePerson is one person, by GitHub's id and the login it resolved from.
	GranteePerson ShareGrantee = "person"
	// GranteeWriters is everyone GitHub says may write the workspace's repository, each
	// proved when they use it.
	GranteeWriters ShareGrantee = "writers"
)

// WorkspaceShare is one share of a workspace: whom it names, at what role, and who
// granted it when.
type WorkspaceShare struct {
	// Grantee is person or writers.
	Grantee ShareGrantee `json:"grantee"`
	// Login and GitHubID are a person's: the login as it was when the share was made,
	// and GitHub's id for them, which decides. Empty for the writers.
	Login    string `json:"login,omitempty"`
	GitHubID int64  `json:"github_id,omitempty"`
	// Role is viewer or collaborator.
	Role      ShareRole `json:"role"`
	GrantedBy string    `json:"granted_by"`
	GrantedAt string    `json:"granted_at"`
	UpdatedAt string    `json:"updated_at"`
}

// ShareRequest is a share asked by a workspace's owner: whom it names, exactly one of a
// person by login or the writers, and the role it gives.
type ShareRequest struct {
	// Login is the person's GitHub login, resolved to GitHub's id once, here.
	Login string `json:"login,omitempty"`
	// Writers, true, names everyone GitHub says may write the workspace's repository,
	// each proved when they use it.
	Writers bool `json:"writers,omitempty"`
	// Role is viewer (the workspace and its previews) or collaborator (a terminal
	// too, which drives its agent on the owner's sign-in).
	Role ShareRole `json:"role"`
	// AcknowledgeOwnerAccess, true, is the owner's acknowledgement of what a collaborator
	// reaches (workspace.ShareNotice), which a collaborator share requires; a viewer's
	// needs none.
	AcknowledgeOwnerAccess bool `json:"acknowledge_owner_access,omitempty"`
}

// OpenAPIOneOf is the members a share names its one grantee by, exactly one of them set: the person's login,
// or the writers (#1334).
func (ShareRequest) OpenAPIOneOf() [][]string { return [][]string{{"login"}, {"writers"}} }

// ShareRole is what a share lets its grantee do (#1334): the closed set workspace.Roles names, which a test
// holds these to.
type ShareRole string

// WorkspaceRequest is an explicit request a workspace has not yet carried out, empty for none
// (internal/workspace's Requests, which a test holds this set to).
type WorkspaceRequest string

// A workspace's requests.
const (
	RequestNone    WorkspaceRequest = ""
	RequestSuspend WorkspaceRequest = "suspend"
	RequestResume  WorkspaceRequest = "resume"
	RequestDestroy WorkspaceRequest = "destroy"
	RequestRecover WorkspaceRequest = "recover"
)

// WorkspaceRole is what a person reaches a workspace as: its owner, or a person it is shared with in a
// ShareRole.
type WorkspaceRole string

// What a person reaches a workspace as.
const (
	WorkspaceOwner        WorkspaceRole = "owner"
	WorkspaceViewer       WorkspaceRole = "viewer"
	WorkspaceCollaborator WorkspaceRole = "collaborator"
)

// ShareGrantee is who a share names: one person, or every person who may write its repository.
type ShareGrantee string

// The roles a share gives.
const (
	ShareRoleViewer       ShareRole = "viewer"
	ShareRoleCollaborator ShareRole = "collaborator"
)

// ShareResponse is a share made, changed or revoked.
type ShareResponse struct {
	Workspace string         `json:"workspace"`
	Share     WorkspaceShare `json:"share"`
	// Revoked says the share was revoked; a share made or changed is false.
	Revoked bool `json:"revoked"`
	// Notice is what a share means for its owner, said at every share made or changed:
	// a collaborator drives their agent on their sign-in, can read and write their home and
	// read the workspace's secrets, and what they leave there outlives revoking them.
	Notice string `json:"notice,omitempty"`
}

// CreateWorkspaceRequest asks for a workspace.
type CreateWorkspaceRequest struct {
	// Repository is owner/name, a repository the deployment serves and its owner's
	// workspaces App reaches; required but with Resume, where empty is the conversation's
	// own workspace's repository.
	Repository string `json:"repository,omitempty"`
	// Name is a lowercase DNS label, unique among the owner's open workspaces.
	Name string `json:"name"`
	// Golden is the golden to restore from; empty is the newest published golden of
	// the repository.
	Golden string `json:"golden,omitempty"`
	// Ref is the branch, tag or whole commit its checkout is cloned at (#1150); empty is
	// the repository's default branch. A branch is checked out as a local branch
	// tracking origin's, and a tag or a commit leaves HEAD detached.
	Ref string `json:"ref,omitempty"`
	// Resume is a conversation of the asker's, by its id, that the new workspace's agent
	// resumes rather than beginning a new one (#1037); none of their open workspaces may
	// still hold it. An empty repository is the one its workspace was of, and an empty
	// ref the branch that workspace's guest last said its checkout was on.
	// Given empty, it is refused: an unset variable is never a new conversation.
	Resume *string `json:"resume,omitempty"`
	// AcceptUnsettled resumes a conversation whose workspace was stopped before its home was
	// written back, whose latest turns may be missing from the home (#1316): without it, such
	// a resume is refused, saying why.
	AcceptUnsettled bool `json:"accept_unsettled,omitempty"`
	// Prompt is the task the workspace's agent is asked when its conversation begins (#519),
	// as a scheduled run's agent is asked its schedule's prompt: at most 8 KiB of printable
	// text, never beside Resume, whose conversation was asked before. Its guest runs it as a
	// scheduled run's agent: an agent that crashes is started again to go on with it.
	Prompt string `json:"prompt,omitempty"`
	// PermissionMode is how the agent asks for a tool's permission while it runs the task:
	// auto (the default), acceptEdits or bypassPermissions; only beside Prompt.
	PermissionMode AskedMode `json:"permission_mode,omitempty"`
	// Host is the host the workspace is placed on, by its node name (#519): placed there or
	// refused with host_full, host_no_golden or host_unavailable, never elsewhere. Empty is any
	// host with room.
	Host string `json:"host,omitempty"`
	// Size is the size of its repository's golden it starts from, by the name the repository's
	// .billet/golden.yaml declares it by (#519); never beside a golden named. Empty is the first
	// declared size that has a golden, or, where the repository declares none, its newest golden.
	Size string `json:"size,omitempty"`
}

// HostState is the state a host a create may name is in (#519), a closed set.
type HostState string

// The states a host a create may name is in.
const (
	// HostRoom is a host a create naming it would be placed on now.
	HostRoom HostState = "room"
	// HostFull is a host that would take it, with no room now.
	HostFull HostState = "full"
	// HostNoGolden is a host that runs workspaces and cannot restore the golden.
	HostNoGolden HostState = "no_golden"
)

// HostChoicesResponse is the hosts a create of a repository may name (#519), each by the judgement a
// create naming it makes; a host such a create would find unavailable is not among them.
type HostChoicesResponse struct {
	// Hosts are by name.
	Hosts []HostChoice `json:"hosts"`
	// Size is the size of the golden the hosts were judged for, by the name its repository declares it
	// by (#519); absent where the repository declares none, or the golden is the base golden.
	Size string `json:"size,omitempty"`
	// Sizes are the sizes the repository declares that have a published golden, in its declaration's
	// order: what a create's size may name. Absent where it declares none.
	Sizes []GoldenSizeChoice `json:"sizes,omitempty"`
}

// GoldenSizeChoice is one size of a repository's goldens a create may ask for (#519), as its
// .billet/golden.yaml declares it.
type GoldenSizeChoice struct {
	Name        string `json:"name"`
	VCPU        int    `json:"vcpu"`
	MemoryBytes int64  `json:"memory_bytes"`
}

// HostChoice is one host a create may name.
type HostChoice struct {
	// Name is its node name, which a create's host names.
	Name string `json:"name"`
	// State is room, full or no_golden.
	State HostState `json:"state"`
	// FreeVCPU and FreeMemoryBytes are what it has free now, shown only to the people who see the
	// deployment's fleet; absent for everyone else.
	FreeVCPU        *int   `json:"free_vcpu,omitempty"`
	FreeMemoryBytes *int64 `json:"free_memory_bytes,omitempty"`
}

// RecoverWorkspaceRequest is a recovery's request body, which may be absent (#1770).
type RecoverWorkspaceRequest struct {
	// AcknowledgeLoss is the owner's acknowledgement that a recovery gives up the workspace's
	// memory, its system disk and its suspensions for good, required of every client but the
	// owner's own hand (billet's command line and a session): a connector's call may be an
	// agent's, reading what someone else wrote.
	AcknowledgeLoss bool `json:"acknowledge_loss,omitempty"`
}

// SuspendWorkspaceRequest asks for a suspend; a suspend with no body is one with none of it.
type SuspendWorkspaceRequest struct {
	// EndHolders ends the processes holding the workspace's home rather than have the suspension
	// refused for them (#514 (d)).
	EndHolders bool `json:"end_holders,omitempty"`
}

// WorkspaceHolders are the processes holding a workspace's owner's home as its guest named them,
// at most eight, and how many more it counted: the guest's words (#514 (d)).
type WorkspaceHolders struct {
	Named []WorkspaceHolder `json:"named"`
	More  int               `json:"more"`
}

// WorkspaceHolder is one process holding a workspace's owner's home, as its guest named it.
type WorkspaceHolder struct {
	PID     int    `json:"pid"`
	User    string `json:"user"`
	Command string `json:"command"`
	Path    string `json:"path"`
}

// ForkWorkspaceRequest asks for a fork of a running workspace.
type ForkWorkspaceRequest struct {
	Name string `json:"name"`
	// Branch is the fork's new branch; empty is billet/<name>.
	Branch string `json:"branch,omitempty"`
}

// NewerGolden is a repository's newest golden, newer than the one a workspace was restored
// from (#1588).
type NewerGolden struct {
	// ID is the golden, and PublishedAt when it was published.
	ID          string `json:"id"`
	PublishedAt string `json:"published_at"`
	// Commit is the commit its repository's declaration was read at, absent for a golden of
	// its image alone.
	Commit string `json:"commit,omitempty"`
	// ReplacesBase says the workspace was restored from the deployment's base golden, and its
	// repository has a golden of its own since.
	ReplacesBase bool `json:"replaces_base,omitempty"`
}

// GoldenRequest is a person's request for a repository's first golden (#1588), as its requester
// reads it.
type GoldenRequest struct {
	ID         string `json:"id"`
	Repository string `json:"repository"`
	// RequestedBy is the requester's GitHub login when it was asked, and Note their own words.
	RequestedBy string `json:"requested_by"`
	Note        string `json:"note,omitempty"`
	// State is requested (not yet decided), building (approved, its golden building), built,
	// failed, refused or cancelled.
	State       GoldenRequestState `json:"state"`
	RequestedAt string             `json:"requested_at"`
	// Golden is the golden its approval is building, or built.
	Golden    string `json:"golden,omitempty"`
	DecidedAt string `json:"decided_at,omitempty"`
	// Detail is why it ended as it did: an operator's reason for a refusal, or its golden's end.
	Detail string `json:"detail,omitempty"`
	// BuildOutput, on one request read alone, is what its golden's build said where it failed at
	// its hold: the last lines of the build's own report, its warm-up's output among them, at most
	// 8 KiB. It is the build's guest's own word, not billet's, withheld where it could carry a
	// token.
	BuildOutput string `json:"build_output,omitempty"`
	// BuildOutputUnread, on one request read alone, says its golden's failed build may have said
	// something that could not be read: GitHub did not prove again that the caller may write its
	// repository, or the ledger could not be read. Never set beside BuildOutput.
	BuildOutputUnread bool `json:"build_output_unread,omitempty"`
}

// GoldenRequestBody asks for a repository's first golden.
type GoldenRequestBody struct {
	// Repository is owner/name, one the caller may write and that has no golden of its own.
	Repository string `json:"repository"`
	// Note is the caller's own words to the operator who decides it, at most 512 bytes.
	Note string `json:"note,omitempty"`
}

// GoldenRequestResponse is a request recorded, or, Pending, the one already open for its
// repository, answered as it is.
type GoldenRequestResponse struct {
	GoldenRequest
	Pending bool `json:"pending,omitempty"`
}

// GoldenRequestList is a person's requests, newest first.
type GoldenRequestList struct {
	Requests []GoldenRequest `json:"requests"`
}

// RepositoryGoldenRequest is what a workspace restored from the deployment's base golden says of
// its repository's request for a first golden: the open one, else the newest, by its id, state and
// when it was asked; or, with none, that one may be asked. Never who asked.
type RepositoryGoldenRequest struct {
	ID          string             `json:"id,omitempty"`
	State       GoldenRequestState `json:"state,omitempty"`
	RequestedAt string             `json:"requested_at,omitempty"`
	Requestable bool               `json:"requestable,omitempty"`
}

// WorkspaceState is where a workspace is in its life, as the API answers it (#1328): the workspace's own
// states (internal/workspace), and store_lost for one whose destroy ended without discarding its checkout
// because an operator acknowledged its store lost (#1085).
type WorkspaceState string

// The states a workspace is answered in.
const (
	WorkspaceCreating      WorkspaceState = "creating"
	WorkspaceRunning       WorkspaceState = "running"
	WorkspaceSuspending    WorkspaceState = "suspending"
	WorkspaceSuspended     WorkspaceState = "suspended"
	WorkspaceResuming      WorkspaceState = "resuming"
	WorkspaceDestroying    WorkspaceState = "destroying"
	WorkspaceDestroyed     WorkspaceState = "destroyed"
	WorkspaceFailed        WorkspaceState = "failed"
	WorkspaceNeedsRecovery WorkspaceState = "needs_recovery"
	WorkspaceStoreLost     WorkspaceState = "store_lost"
)

// CloneState is what became of a workspace's clone of its repository (#1150): internal/workspace's states,
// and empty where none was asked, as for a fork.
type CloneState string

// The states a clone is answered in.
const (
	CloneNone    CloneState = ""
	ClonePending CloneState = "pending"
	CloneCloned  CloneState = "cloned"
	CloneRefused CloneState = "refused"
)

// SetupStatus is where a workspace's setup is, as its guest says (#1588): internal/guestsetup's states.
type SetupStatus string

// The states a setup is answered in.
const (
	SetupNotAsked     SetupStatus = "not_asked"
	SetupNoneDeclared SetupStatus = "none_declared"
	SetupRunning      SetupStatus = "running"
	SetupRan          SetupStatus = "ran"
	SetupFailed       SetupStatus = "failed"
)

// SetupReason is why a setup failed, as its guest says: internal/guestsetup's reasons.
type SetupReason string

// The reasons a failed setup is answered with.
const (
	SetupDeclarationRefused SetupReason = "declaration_refused"
	SetupCheckoutUnread     SetupReason = "checkout_unread"
	SetupStackFailed        SetupReason = "stack_failed"
	SetupStackUnhealthy     SetupReason = "stack_unhealthy"
	SetupWarmUpFailed       SetupReason = "warm_up_failed"
	SetupStartFailed        SetupReason = "start_failed"
	SetupTimedOut           SetupReason = "timed_out"
	SetupNotStarted         SetupReason = "not_started"
	SetupStopped            SetupReason = "stopped"
)

// TaskState is where a task an MCP client asked is (#1623): internal/workspace's task request states.
type TaskState string

// The states a task is answered in.
const (
	TaskWaiting    TaskState = "waiting"
	TaskDelivering TaskState = "delivering"
	TaskDelivered  TaskState = "delivered"
	TaskDiscarded  TaskState = "discarded"
	TaskRefused    TaskState = "refused"
	TaskUnknown    TaskState = "unknown"
)

// GoldenRequestState is where a request for a repository's first golden is (#1588): internal/workspace's
// request states.
type GoldenRequestState string

// The states a request for a first golden is answered in.
const (
	GoldenRequestRequested GoldenRequestState = "requested"
	GoldenRequestBuilding  GoldenRequestState = "building"
	GoldenRequestBuilt     GoldenRequestState = "built"
	GoldenRequestFailed    GoldenRequestState = "failed"
	GoldenRequestRefused   GoldenRequestState = "refused"
	GoldenRequestCancelled GoldenRequestState = "cancelled"
)
