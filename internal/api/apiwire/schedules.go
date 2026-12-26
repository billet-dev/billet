package apiwire

// ScheduleRule is when a schedule runs (#1321), as the editor offers it: every Interval (1
// to 12) Units (day, week or month); for a day rule of interval 1 or a week rule, on Days
// (monday to sunday); for a month rule, on the Position (first, second, third, fourth or
// last) Day (monday to sunday, day or weekday); at At, a half hour as HH:MM in the
// deployment's timezone.
type ScheduleRule struct {
	Interval int          `json:"interval"`
	Unit     RuleUnit     `json:"unit"`
	Days     []Weekday    `json:"days,omitempty"`
	Position RulePosition `json:"position,omitempty"`
	Day      RuleDay      `json:"day,omitempty"`
	At       string       `json:"at"`
}

// ScheduleRequest is a new schedule of the caller's: a workspace of Repository at Ref (empty
// for its default branch), from Golden (empty for its newest), whose agent is asked Prompt in
// PermissionMode (auto, the default, acceptEdits or bypassPermissions) and given TimeLimit (a Go
// duration, empty for an hour); the run's workspace is then ended by End (destroy,
// keep_hours or keep), KeepHours for keep_hours.
type ScheduleRequest struct {
	Name           string        `json:"name"`
	Repository     string        `json:"repository"`
	Ref            string        `json:"ref,omitempty"`
	Golden         string        `json:"golden,omitempty"`
	Prompt         string        `json:"prompt"`
	Agent          ScheduleAgent `json:"agent,omitempty"`
	PermissionMode SettableMode  `json:"permission_mode,omitempty"`
	TimeLimit      string        `json:"time_limit,omitempty"`
	End            EndPolicy     `json:"end,omitempty"`
	KeepHours      int           `json:"keep_hours,omitempty"`
	Rule           ScheduleRule  `json:"rule"`
	// MaxSuspended is how many of its runs' workspaces may be suspended at once before it fires
	// nothing more (#1429), within the caller's workspace cap; absent, 2.
	MaxSuspended int `json:"max_suspended,omitempty"`
}

// ScheduleEdit changes a schedule: each member given replaces the schedule's, each absent
// keeps it. Paused pauses or resumes it.
type ScheduleEdit struct {
	Ref            *string       `json:"ref,omitempty"`
	Golden         *string       `json:"golden,omitempty"`
	Prompt         *string       `json:"prompt,omitempty"`
	PermissionMode *SettableMode `json:"permission_mode,omitempty"`
	TimeLimit      *string       `json:"time_limit,omitempty"`
	End            *EndPolicy    `json:"end,omitempty"`
	KeepHours      *int          `json:"keep_hours,omitempty"`
	Rule           *ScheduleRule `json:"rule,omitempty"`
	Paused         *bool         `json:"paused,omitempty"`
	MaxSuspended   *int          `json:"max_suspended,omitempty"`
}

// ScheduleResponse is one of the caller's schedules.
type ScheduleResponse struct {
	ID             string         `json:"id"`
	Name           string         `json:"name"`
	Repository     string         `json:"repository"`
	Ref            string         `json:"ref,omitempty"`
	Golden         string         `json:"golden,omitempty"`
	Prompt         string         `json:"prompt"`
	Agent          ScheduleAgent  `json:"agent"`
	PermissionMode PermissionMode `json:"permission_mode"`
	TimeLimit      string         `json:"time_limit"`
	End            EndPolicy      `json:"end"`
	KeepHours      int            `json:"keep_hours,omitempty"`
	Rule           ScheduleRule   `json:"rule"`
	// MaxSuspended is how many of its runs' workspaces may be suspended at once before it fires
	// nothing more (#1429): a run past it is refused suspended_held.
	MaxSuspended int `json:"max_suspended,omitempty"`
	// Description is the rule as the editor's row reads.
	Description string `json:"description"`
	// Timezone is the zone the rule is read in, the deployment's.
	Timezone string `json:"timezone"`
	Paused   bool   `json:"paused"`
	Deleted  bool   `json:"deleted,omitempty"`
	// NextRunAt is the next slot, RFC 3339 in UTC, empty when paused; NextRunIn says how far
	// it is in the editor's words, "in 14 hours".
	NextRunAt string `json:"next_run_at,omitempty"`
	NextRunIn string `json:"next_run_in,omitempty"`
	// PermissionNote is said beside a schedule saved in the default permission mode, which
	// no schedule is saved in any more: its runs are refused (mode_unsaved) until its owner
	// saves it in another.
	PermissionNote string `json:"permission_note,omitempty"`
	// Confirmation is said beside a paused schedule in auto or acceptEdits: it runs nothing
	// until its owner resumes it by their own hand (#1321, #1623).
	Confirmation string `json:"confirmation,omitempty"`
	// GoldenNote is said beside a schedule whose next run's golden is recorded too old for a
	// scheduled run (#1321): its runs end golden_too_old until the golden is built again. Said
	// only on a recorded revision, never on could-not-tell.
	GoldenNote string `json:"golden_note,omitempty"`
	// HeldNote is said beside a schedule whose runs hold its cap of workspaces (max_suspended), each
	// suspended or kept because its owner's home could not be written back, naming them: its next run
	// is refused suspended_held until its owner resumes or removes one.
	HeldNote string `json:"held_note,omitempty"`
	// RevocationNote is said beside a schedule billet paused when the session or token that made or
	// last changed it was revoked (#1421), naming that credential: it runs nothing until its owner
	// resumes it by their own hand.
	RevocationNote string `json:"revocation_note,omitempty"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
	// MadeBy and ChangedBy are billet's record of the grants that made the schedule and last
	// changed it (#1656), shown labelled as billet's record.
	MadeBy    ScheduleAttribution `json:"made_by"`
	ChangedBy ScheduleAttribution `json:"changed_by"`
}

// ScheduleAttribution is billet's record of a grant that acted on a schedule (#1656). Recorded
// false is a schedule written before billet kept one: could-not-tell, its client and own hand
// absent, never a grant that was not its owner's own hand.
type ScheduleAttribution struct {
	Recorded bool `json:"recorded"`
	// Client is the client the grant acted through: a billet-minted token's client id
	// (billet-cli for billet's own command line), session for a browser session, or issuer for
	// an issuer's bearer token.
	Client string `json:"client,omitempty"`
	// OwnHand says the grant was its person's own hand: a browser session or billet's command
	// line.
	OwnHand *bool `json:"own_hand,omitempty"`
	// Description is the record in words: "through billet's command line, your own hand".
	Description string `json:"description"`
}

// ScheduleList is the caller's schedules, by name.
type ScheduleList struct {
	Schedules []ScheduleResponse `json:"schedules" nullable:"false"`
}

// RunResponse is one run of one of the caller's schedules.
type RunResponse struct {
	ID         string `json:"id"`
	ScheduleID string `json:"schedule_id"`
	// Slot is the run's slot, RFC 3339 in UTC; Manual a run its owner asked now.
	Slot   string `json:"slot"`
	Manual bool   `json:"manual,omitempty"`
	// State is firing, starting, running, ending or ended; Outcome and Reason how it ended,
	// each from a closed set.
	State   RunState   `json:"state"`
	Outcome RunOutcome `json:"outcome,omitempty"`
	Reason  RunReason  `json:"reason,omitempty"`
	// WorkspaceID and WorkspaceName are the run's workspace, Renamed its name suffixed past
	// one taken.
	WorkspaceID   string `json:"workspace_id,omitempty"`
	WorkspaceName string `json:"workspace_name,omitempty"`
	Renamed       bool   `json:"renamed,omitempty"`
	// Conversation is the agent's conversation; SessionTitle what its Remote Control session
	// is called in the owner's claude.ai/code list, which SessionURL opens.
	Conversation string `json:"conversation,omitempty"`
	SessionTitle string `json:"session_title,omitempty"`
	SessionURL   string `json:"session_url,omitempty"`
	StartedAt    string `json:"started_at,omitempty"`
	EndedAt      string `json:"ended_at,omitempty"`
	// AgentState is what the agent's hooks last recorded, as its guest reported it.
	AgentState RunAgentState `json:"agent_state,omitempty"`
	// AgentRestarts is how many times its guest's supervisor started its agent again after a
	// crash, each told to go on with its task (#1464), and AgentOwnerStarts how many times its
	// owner started it again (#1462): the guest's word, and none omitted.
	AgentRestarts    int `json:"agent_restarts,omitempty"`
	AgentOwnerStarts int `json:"agent_owner_starts,omitempty"`
	// Branch is the branch its checkout was on, its guest's claim; BranchPushed what GitHub
	// said of it (pushed, not_pushed or unknown); PRNumber and PRURL the pull request whose
	// head GitHub said it is.
	Branch       string       `json:"branch,omitempty"`
	BranchPushed BranchPushed `json:"branch_pushed,omitempty"`
	PRNumber     int          `json:"pr_number,omitempty"`
	PRURL        string       `json:"pr_url,omitempty"`
	// PRBy is who opened that pull request (billet, only from GitHub's own answer to billet's
	// open, or found, one GitHub already had open); Publish what billet's publish of a finished
	// run's branch came to (opened, found, refused or unread, #1321), and PublishDetail why it
	// refused, from a closed set.
	PRBy          PRBy          `json:"pr_by,omitempty"`
	Publish       Publish       `json:"publish,omitempty"`
	PublishDetail PublishDetail `json:"publish_detail,omitempty"`
	// Removal is what became of its workspace's removal (requested, removed, refused, unread or
	// kept, #1429), RemovalDetail why one was refused or could not be read, and RemoveAfter when a
	// kept one is due.
	Removal       Removal       `json:"removal,omitempty"`
	RemovalDetail RemovalDetail `json:"removal_detail,omitempty"`
	RemoveAfter   string        `json:"remove_after,omitempty"`
	// Suspension is what became of the suspend that stops the agent of a run billet ended
	// before its agent finished, whose workspace stays (due, requested, done or refused): a
	// workspace its run suspended stays, counted against its owner's workspace cap, until
	// they resume or remove it.
	Suspension Suspension `json:"suspension,omitempty"`
	// SuspensionDetail is why a refused suspend is refused where the ledger can say it (#1459):
	// no_sealing_key, the deployment holding no sealing key, which an operator makes with billet
	// sealing key init.
	SuspensionDetail SuspensionDetail `json:"suspension_detail,omitempty"`
	CreatedAt        string           `json:"created_at"`
}

// RunList is one schedule's runs, newest first.
type RunList struct {
	Runs []RunResponse `json:"runs" nullable:"false"`
}
