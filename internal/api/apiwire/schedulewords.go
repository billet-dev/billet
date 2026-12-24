package apiwire

// THE SCHEDULES' CLOSED WORDS (#2111), each internal/schedule's own (or, for a removal's detail,
// internal/workspace's), which a test of the API holds these sets to both ways: apiwire imports nothing of
// billet's, so the words are its own and the test is what keeps them one set.

// RuleUnit is what a rule counts its interval in.
type RuleUnit string

// The units a rule counts in.
const (
	UnitDay   RuleUnit = "day"
	UnitWeek  RuleUnit = "week"
	UnitMonth RuleUnit = "month"
)

// Weekday is a day of the week as a rule names it.
type Weekday string

// The days of the week.
const (
	Monday    Weekday = "monday"
	Tuesday   Weekday = "tuesday"
	Wednesday Weekday = "wednesday"
	Thursday  Weekday = "thursday"
	Friday    Weekday = "friday"
	Saturday  Weekday = "saturday"
	Sunday    Weekday = "sunday"
)

// RulePosition is which of a month's days a month rule fires on.
type RulePosition string

// The positions of a month rule.
const (
	PositionFirst  RulePosition = "first"
	PositionSecond RulePosition = "second"
	PositionThird  RulePosition = "third"
	PositionFourth RulePosition = "fourth"
	PositionLast   RulePosition = "last"
)

// RuleDay is the kind of day a month rule's position counts: a weekday, any day, or a working day.
type RuleDay string

// The kinds of day a month rule counts.
const (
	DayMonday    RuleDay = "monday"
	DayTuesday   RuleDay = "tuesday"
	DayWednesday RuleDay = "wednesday"
	DayThursday  RuleDay = "thursday"
	DayFriday    RuleDay = "friday"
	DaySaturday  RuleDay = "saturday"
	DaySunday    RuleDay = "sunday"
	DayAny       RuleDay = "day"
	DayWeekday   RuleDay = "weekday"
)

// ScheduleAgent is the coding agent a schedule's runs start.
type ScheduleAgent string

// The agents a schedule may start.
const AgentClaudeCode ScheduleAgent = "claude-code"

// PermissionMode is the permission mode a schedule's runs start their agent in.
type PermissionMode string

// The permission modes.
const (
	PermissionDefault     PermissionMode = "default"
	PermissionAcceptEdits PermissionMode = "acceptEdits"
	PermissionAuto        PermissionMode = "auto"
	PermissionBypass      PermissionMode = "bypassPermissions"
)

// SettableMode is a permission mode a schedule may be saved in: every PermissionMode but default, which no
// schedule is saved in any more and only an older schedule's answer names.
type SettableMode string

// The permission modes a schedule may be saved in.
const (
	SettableAcceptEdits SettableMode = "acceptEdits"
	SettableAuto        SettableMode = "auto"
	SettableBypass      SettableMode = "bypassPermissions"
)

// EndPolicy is what becomes of a run's workspace once the run ends.
type EndPolicy string

// The end policies.
const (
	EndDestroy   EndPolicy = "destroy"
	EndKeepHours EndPolicy = "keep_hours"
	EndKeep      EndPolicy = "keep"
)

// RunState is where a scheduled run is.
type RunState string

// The run's states.
const (
	RunFiring   RunState = "firing"
	RunStarting RunState = "starting"
	RunRunning  RunState = "running"
	RunEnding   RunState = "ending"
	RunEnded    RunState = "ended"
)

// RunOutcome is how a scheduled run ended.
type RunOutcome string

// The run's outcomes.
const (
	OutcomeFinished   RunOutcome = "finished"
	OutcomeTimedOut   RunOutcome = "timed_out"
	OutcomeFailed     RunOutcome = "failed"
	OutcomeRefused    RunOutcome = "refused"
	OutcomeSkipped    RunOutcome = "skipped"
	OutcomeMissed     RunOutcome = "missed"
	OutcomeEndedEarly RunOutcome = "ended_early"
)

// RunReason is why a scheduled run ended as it did.
type RunReason string

// The run's reasons.
const (
	ReasonOverlap            RunReason = "overlap"
	ReasonConcurrentRuns     RunReason = "quota_concurrent_runs"
	ReasonRunsPerDay         RunReason = "quota_runs_per_day"
	ReasonNoHome             RunReason = "no_home"
	ReasonSuspendedHeld      RunReason = "suspended_held"
	ReasonNoWriteAccess      RunReason = "no_write_access"
	ReasonGitHubUnanswered   RunReason = "github_unanswered"
	ReasonNoCapacity         RunReason = "no_capacity"
	ReasonNoGolden           RunReason = "no_golden"
	ReasonWorkspaceCap       RunReason = "workspace_cap"
	ReasonStartWindowPassed  RunReason = "start_window_passed"
	ReasonStartTimeout       RunReason = "start_timeout"
	ReasonWorkspaceFailed    RunReason = "workspace_failed"
	ReasonAgentNotStarted    RunReason = "agent_not_started"
	ReasonAgentExited        RunReason = "agent_exited"
	ReasonScheduleDeleted    RunReason = "schedule_deleted"
	ReasonSchedulePaused     RunReason = "schedule_paused"
	ReasonGoldenNetwork      RunReason = "golden_network"
	ReasonGoldenTooOld       RunReason = "golden_too_old"
	ReasonNodeTooOld         RunReason = "node_too_old"
	ReasonGoldenStale        RunReason = "golden_stale"
	ReasonModeUnsaved        RunReason = "mode_unsaved"
	ReasonScheduleUnreadable RunReason = "schedule_unreadable"
	ReasonStorageCap         RunReason = "storage_cap"
)

// RunAgentState is what a run's agent's hooks last recorded doing, as its guest reported it: the guest's
// own words, of which the controller records only these, and keeps the last through a read that recorded
// nothing.
type RunAgentState string

// What a run's agent last recorded doing.
const (
	RunAgentWorking  RunAgentState = "working"
	RunAgentWaiting  RunAgentState = "waiting"
	RunAgentFinished RunAgentState = "finished"
)

// BranchPushed is what GitHub said of a run's branch.
type BranchPushed string

// What GitHub said of a run's branch.
const (
	BranchIsPushed  BranchPushed = "pushed"
	BranchNotPushed BranchPushed = "not_pushed"
	BranchUnknown   BranchPushed = "unknown"
)

// PRBy is who opened the pull request a run records.
type PRBy string

// Who opened a run's pull request.
const (
	PRByBillet PRBy = "billet"
	PRByFound  PRBy = "found"
)

// Publish is what billet's publish of a finished run's branch came to.
type Publish string

// What a publish came to.
const (
	PublishOpened  Publish = "opened"
	PublishFound   Publish = "found"
	PublishRefused Publish = "refused"
	PublishUnread  Publish = "unread"
)

// PublishDetail is why a publish refused.
type PublishDetail string

// Why a publish refused.
const (
	PublishBaseBranch      PublishDetail = "base_branch"
	PublishBranchDiffers   PublishDetail = "branch_differs"
	PublishNoCommits       PublishDetail = "no_commits"
	PublishRejected        PublishDetail = "rejected"
	PublishRemoteRefused   PublishDetail = "remote_refused"
	PublishLayout          PublishDetail = "layout"
	PublishAuth            PublishDetail = "auth"
	PublishGoldenTooOld    PublishDetail = "golden_too_old"
	PublishNodeTooOld      PublishDetail = "node_too_old"
	PublishNoWriteAccess   PublishDetail = "no_write_access"
	PublishNotTheRuns      PublishDetail = "not_the_runs"
	PublishCommitsUnlisted PublishDetail = "commits_unlisted"
)

// Removal is what became of a run's workspace's removal.
type Removal string

// What became of a removal.
const (
	RemovalRequested Removal = "requested"
	RemovalRemoved   Removal = "removed"
	RemovalRefused   Removal = "refused"
	RemovalUnread    Removal = "unread"
	RemovalKept      Removal = "kept"
)

// RemovalDetail is why a run's workspace's removal was refused, its workspace's own refusal.
type RemovalDetail string

// Why a removal was refused.
const (
	RemovalDetailUnsaved               RemovalDetail = "unsaved"
	RemovalDetailUnread                RemovalDetail = "unread"
	RemovalDetailNotRunning            RemovalDetail = "not_running"
	RemovalDetailUnsavedAgentRestarted RemovalDetail = "unsaved_agent_restarted"
	RemovalDetailUnreadAgentRestarted  RemovalDetail = "unread_agent_restarted"
	RemovalDetailUnsavedAgentStopped   RemovalDetail = "unsaved_agent_stopped"
	RemovalDetailUnreadAgentStopped    RemovalDetail = "unread_agent_stopped"

	RemovalDetailHomeUnreachable               RemovalDetail = "home_unreachable"
	RemovalDetailHomeUnsettled                 RemovalDetail = "home_unsettled"
	RemovalDetailHomeUnreachableAgentRestarted RemovalDetail = "home_unreachable_agent_restarted"
	RemovalDetailHomeUnsettledAgentRestarted   RemovalDetail = "home_unsettled_agent_restarted"
	RemovalDetailHomeUnreachableAgentStopped   RemovalDetail = "home_unreachable_agent_stopped"
	RemovalDetailHomeUnsettledAgentStopped     RemovalDetail = "home_unsettled_agent_stopped"
)

// Suspension is what became of the suspend that stops a run's agent.
type Suspension string

// What became of a suspend.
const (
	SuspensionDue       Suspension = "due"
	SuspensionRequested Suspension = "requested"
	SuspensionDone      Suspension = "done"
	SuspensionRefused   Suspension = "refused"
)

// SuspensionDetail is why a refused suspend is refused, where the ledger can say it.
type SuspensionDetail string

// SuspensionNoSealingKey is the deployment holding no sealing key, which an operator makes with billet
// sealing key init.
const SuspensionNoSealingKey SuspensionDetail = "no_sealing_key"
