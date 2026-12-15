package schedule

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Schedule is one schedule as the ledger holds it.
type Schedule struct {
	ID string
	// Owner and Organisation are names, words only; OwnerID, OrganisationID and
	// RepositoryID are GitHub's ids, which every proof of the owner asks by.
	Owner, Organisation     string
	OwnerID, OrganisationID int64
	Repository              string
	RepositoryID            int64
	Name                    string
	Ref                     string
	GoldenID                string
	Prompt                  string
	Agent                   Agent
	PermissionMode          PermissionMode
	TimeLimit               time.Duration
	End                     EndPolicy
	KeepHours               int
	Rule                    Rule
	Anchor                  time.Time
	Timezone                string
	NextSlot                time.Time
	PausedAt, DeletedAt     time.Time
	// PausedBy is the credential whose revocation paused the schedule (#1421), and RevokedAt when,
	// empty for one not paused so; its owner's own hand resumes it, through a credential made since.
	PausedBy             string
	RevokedAt            time.Time
	CreatedBy            string
	CreatedAt, UpdatedAt time.Time
	Epoch                int64
	// MaxSuspended is how many of its runs' workspaces may be suspended at once before it fires
	// nothing more (#1429), DefaultMaxSuspended until its owner sets it, within their workspace cap.
	MaxSuspended int
	// MadeBy and ChangedBy are the grants that made the schedule and last changed it (#1656),
	// billet's record, unrecorded for a schedule written before billet kept one.
	MadeBy, ChangedBy Attribution
}

// Attribution is billet's record of the grant that acted on a schedule (#1656): the client it
// acted through (a billet-minted token's client id, "billet-cli" for billet's own command line,
// "session" for a browser session, "issuer" for an issuer's bearer token, webauth.Grant.Client)
// and whether it was its person's own hand (webauth.Grant.OwnHand). The zero value is no record,
// a schedule written before billet kept one: could-not-tell, never a grant that was not its
// owner's own hand.
type Attribution struct {
	Client  string
	OwnHand bool
	// Credential is the session or token the grant came from, by its ledger row (#1421):
	// SessionCredential's or TokenCredential's, whose revocation pauses the schedule. Empty is a
	// grant billet keeps no row of (an issuer's or a proxy's token), which no revocation reaches.
	Credential string
}

// SessionCredential and TokenCredential name an edge session and a billet-minted token by their
// ledger rows' ids, as a schedule records the credential that made or changed it (#1421).
func SessionCredential(id string) string { return credentialSession + id }

// TokenCredential is SessionCredential's for a token.
func TokenCredential(id string) string { return credentialToken + id }

// SessionCredentials and TokenCredentials match every credential of their kind, as a LIKE pattern:
// what revoking every session or every token pauses the schedules of (#1421).
const (
	SessionCredentials = credentialSession + "%"
	TokenCredentials   = credentialToken + "%"
)

// CredentialRow is the kind ("session" or "token") and the ledger row's id a recorded credential
// names, false for none or one not of billet's grammar.
func CredentialRow(c string) (string, string, bool) {
	if checkCredential(c) != nil || c == "" {
		return "", "", false
	}

	if id, ok := strings.CutPrefix(c, credentialSession); ok {
		return "session", id, true
	}

	id, _ := strings.CutPrefix(c, credentialToken)

	return "token", id, true
}

const (
	credentialSession = "session:"
	credentialToken   = "token:"
	// maxCredential bounds a recorded credential: a prefix and a row's id.
	maxCredential = 256
)

// Recorded says billet's record names the grant.
func (a Attribution) Recorded() bool { return a.Client != "" }

// MaxAttributionClient bounds a recorded client, a registered client's id among them.
const MaxAttributionClient = 16 << 10

// Check holds a to what billet records of a grant: a client named, within its bound, printable
// ASCII as every client billet names is.
func (a Attribution) Check() error {
	switch {
	case a.Client == "":
		return errors.New("no grant is named")
	case len(a.Client) > MaxAttributionClient:
		return fmt.Errorf("the grant's client is longer than %d bytes", MaxAttributionClient)
	}

	for i := range len(a.Client) {
		if c := a.Client[i]; c < 0x21 || c > 0x7e {
			return errors.New("the grant's client is not printable ASCII")
		}
	}

	return checkCredential(a.Credential)
}

// checkCredential holds a recorded credential to its grammar: none, or a session's or a token's
// row id after its prefix, printable ASCII within its bound.
func checkCredential(c string) error {
	if c == "" {
		return nil
	}

	id, ok := strings.CutPrefix(c, credentialSession)
	if !ok {
		id, ok = strings.CutPrefix(c, credentialToken)
	}

	if !ok || id == "" || len(c) > maxCredential {
		return errors.New("the grant's credential is not a session's or a token's")
	}

	for i := range len(id) {
		if ch := id[i]; ch < 0x21 || ch > 0x7e || ch == ':' {
			return errors.New("the grant's credential is not printable ASCII")
		}
	}

	return nil
}

// Paused says s fires nothing until it is resumed.
func (s Schedule) Paused() bool { return !s.PausedAt.IsZero() }

// Deleted says s fires nothing again; its runs are its history.
func (s Schedule) Deleted() bool { return !s.DeletedAt.IsZero() }

// Run is one run of a schedule as the ledger holds it.
type Run struct {
	ID         string
	ScheduleID string
	OwnerID    int64
	Slot       time.Time
	// Manual is a run its owner asked now; Admitted one its owner's quotas counted.
	Manual, Admitted bool
	State            RunState
	Outcome          Outcome
	Reason           Reason
	Epoch            int64
	// TimeLimit, End and KeepHours are its schedule's when it fired.
	TimeLimit time.Duration
	End       EndPolicy
	KeepHours int
	// StartBy is when a run not yet running is failed.
	StartBy     time.Time
	WorkspaceID string
	// ComputeID is the compute its workspace was proved running on: a workspace later
	// running on another (its owner suspended and resumed it) is its owner's, not the run's.
	ComputeID     string
	WorkspaceName string
	// Renamed says WorkspaceName carries a suffix, the first being taken.
	Renamed      bool
	Conversation string
	// LaunchedAt is when its workspace was created, its time limit counted from it;
	// StartedAt when the workspace was proved running.
	LaunchedAt time.Time
	StartedAt  time.Time
	EndedAt    time.Time
	// AgentState, AgentEvent and AgentAt are what its agent last recorded doing (working,
	// waiting or finished) as its guest reported it, and AgentSeenAt when that was read:
	// the guest's word, never cleared by a later read that recorded nothing.
	AgentState  string
	AgentEvent  string
	AgentAt     time.Time
	AgentSeenAt time.Time
	// AgentRestarts is the most restarts its guest's supervisor was seen to count for its agent
	// (#1464), the guest's word; AgentOwnerStarts how many of its owner's starts of the agent were
	// seen while it was open (#1462), and AgentOwnerStartRequest the last one counted, so none is
	// counted twice.
	AgentRestarts          int
	AgentOwnerStarts       int
	AgentOwnerStartRequest string
	// Branch is the branch the run's checkout was on, its guest's claim; BranchPushed what
	// GitHub said of it (Pushed, NotPushed or Unknown), and PRNumber and PRURL the pull
	// request whose head GitHub said it is.
	Branch       string
	BranchPushed string
	PRNumber     int
	PRURL        string
	// PRBy is who opened the pull request it records (#1321): PRByBillet only from GitHub's
	// own 201 to billet's open, PRByFound for one GitHub already had open for the branch.
	PRBy PRBy
	// StartCommit is the commit the run's ref named on GitHub when the run started (#1425), which
	// its branch must hold and add to before billet publishes it; empty for a run started before it
	// was recorded, whose branch is never published.
	StartCommit string
	// Publish is what billet's publish of a finished run's branch came to, PublishDetail why
	// it refused (a closed reason), and PublishSince when it began, which bounds how long the
	// run is held in ending while it cannot be told.
	Publish       Publish
	PublishDetail string
	PublishSince  time.Time
	Removal       Removal
	RemoveAfter   time.Time
	RemovalDetail string
	// Suspension is what became of its workspace's suspend, asked when its time limit ended
	// a run whose workspace stays: due until the ledger takes it.
	Suspension Suspension
	CreatedAt  time.Time
}

// PRBy is who opened the pull request a run records.
type PRBy string

const (
	PRByBillet PRBy = "billet"
	PRByFound  PRBy = "found"
)

// Publish is what billet's publish of a finished run's branch came to (#1321): the agent never
// handles a credential, so billet pushes its branch through its guest and opens its pull
// request through the workspaces App.
type Publish string

const (
	// PublishOpened is a pull request billet opened.
	PublishOpened Publish = "opened"
	// PublishFound is a branch GitHub already had an open pull request for: none was opened.
	PublishFound Publish = "found"
	// PublishRefused is one billet would not publish, or GitHub refused, for a closed reason.
	PublishRefused Publish = "refused"
	// PublishUnread is one GitHub or the guest could not answer about within the bound.
	PublishUnread Publish = "unread"
)

// Why a publish was refused: a closed set, so the run names one without quoting a guest or
// GitHub.
const (
	// PublishBaseBranch is a branch that is the schedule's base or the repository's default,
	// which billet never pushes.
	PublishBaseBranch = "base_branch"
	// PublishBranchDiffers is a branch GitHub holds at a commit the checkout's is not: a stale
	// branch of the same name, a pull request open for it or not, never overwritten nor recorded
	// as the run's. Its runs use another branch, or its owner deletes the stale one.
	PublishBranchDiffers = "branch_differs"
	// PublishNoCommits is a branch with nothing its base lacks.
	PublishNoCommits = "no_commits"
	// PublishRejected is a push the remote refused: the branch it held moved meanwhile.
	PublishRejected = "rejected"
	// PublishRemoteRefused is a push GitHub refused for a rule of its own: a ruleset, push
	// protection, or a token that may not change the repository's workflows.
	PublishRemoteRefused = "remote_refused"
	// PublishLayout is a checkout whose repository could send the push elsewhere, or hand its
	// credential to another.
	PublishLayout = "layout"
	// PublishAuth is a push GitHub refused the credential of.
	PublishAuth = "auth"
	// PublishGoldenTooOld is a workspace whose golden's guest cannot publish: build it again.
	PublishGoldenTooOld = "golden_too_old"
	// PublishNodeTooOld is a workspace on a node too old to publish.
	PublishNodeTooOld = "node_too_old"
	// PublishNoWriteAccess is an owner GitHub no longer lets write the repository.
	PublishNoWriteAccess = "no_write_access"
	// PublishNotTheRuns is a branch billet cannot prove the run's own (#1425): it is not built on
	// the commit the run started from, adds nothing its base does not hold, or adds a commit
	// neither authored nor committed under the identity the run's guest commits as or by its
	// owner's account (authored, for a pull request found open); or the run's start was never
	// recorded.
	PublishNotTheRuns = "not_the_runs"
	// PublishCommitsUnlisted is a branch adding more commits than GitHub lists in one comparison
	// (100), so not every one could be judged (#1425).
	PublishCommitsUnlisted = "commits_unlisted"
)

// What GitHub said of a run's branch.
const (
	Pushed    = "pushed"
	NotPushed = "not_pushed"
	Unknown   = "unknown"
)

// BranchPushes are what GitHub may have said of a run's branch.
func BranchPushes() []string { return []string{Pushed, NotPushed, Unknown} }

// PRBys are who may have opened a run's pull request.
func PRBys() []PRBy { return []PRBy{PRByBillet, PRByFound} }

// Publishes are what a publish may have come to.
func Publishes() []Publish {
	return []Publish{PublishOpened, PublishFound, PublishRefused, PublishUnread}
}

// PublishDetails are why a publish may have refused.
func PublishDetails() []string {
	return []string{PublishBaseBranch, PublishBranchDiffers, PublishNoCommits, PublishRejected,
		PublishRemoteRefused, PublishLayout, PublishAuth, PublishGoldenTooOld, PublishNodeTooOld,
		PublishNoWriteAccess, PublishNotTheRuns, PublishCommitsUnlisted}
}

// TookPrompt says r's agent was ever seen recording that it did something: the guest's
// record is the attempt that runs now, in a workspace made for this run alone, so any of it
// is this run's.
func (r Run) TookPrompt() bool { return r.AgentState != "" }

// Open says r still has something to do.
func (r Run) Open() bool { return r.State != RunEnded }
