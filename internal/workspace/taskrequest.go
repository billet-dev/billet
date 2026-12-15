package workspace

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// A TASK AN MCP CLIENT ASKED FOR A WORKSPACE'S AGENT, WAITING FOR ITS OWNER (#1623). A tool call
// may be an agent's own, reading what someone else wrote, so what an MCP client asks is recorded,
// never asked of an agent, until the workspace's owner confirms it outside MCP; the words, the
// client's name and the token it asked with are kept, the name being the client's own claim.

// TaskRequestState is where a task request is, a closed set.
type TaskRequestState string

const (
	// TaskWaiting is recorded, its owner not yet asked.
	TaskWaiting TaskRequestState = "waiting"
	// TaskDelivering is confirmed by its owner, its running workspace's guest being asked.
	TaskDelivering TaskRequestState = "delivering"
	// TaskDelivered is accepted by its guest, under its StartRequest, or riding its workspace's
	// first launch, which then carries it.
	TaskDelivered TaskRequestState = "delivered"
	// TaskDiscarded is discarded by its owner.
	TaskDiscarded TaskRequestState = "discarded"
	// TaskRefused is confirmed and refused for good: a guest or a node too old for it, or a
	// workspace that ended.
	TaskRefused TaskRequestState = "refused"
	// TaskUnknown is confirmed, its guest asked, and whether it accepted could not be told: never
	// confirmable again, so its owner asks anew once the agent's state shows what became of it.
	TaskUnknown TaskRequestState = "unknown"
)

var taskRequestStates = map[TaskRequestState]bool{TaskWaiting: true, TaskDelivering: true, TaskDelivered: true,
	TaskDiscarded: true, TaskRefused: true, TaskUnknown: true}

// Valid says s is one of the closed set.
func (s TaskRequestState) Valid() bool { return taskRequestStates[s] }

// TaskRequestStates is every state a task request may be in, in its set's order of declaration.
func TaskRequestStates() []TaskRequestState {
	return []TaskRequestState{TaskWaiting, TaskDelivering, TaskDelivered, TaskDiscarded, TaskRefused, TaskUnknown}
}

// Open says a request in s is its workspace's one open request: waiting or being delivered.
func (s TaskRequestState) Open() bool { return s == TaskWaiting || s == TaskDelivering }

// TaskRequest is a task an MCP client asked for a workspace's agent.
type TaskRequest struct {
	ID, WorkspaceID string
	// Prompt and PermissionMode are the words the client asked, never asked of an agent before
	// the owner confirms them.
	Prompt, PermissionMode string
	// AskedByClient is the name the client gave itself, its own claim; AskedByToken the edge token
	// it asked with.
	AskedByClient, AskedByToken string
	AskedAt                     time.Time
	State                       TaskRequestState
	// StartRequest is the start its guest accepted it under; DecidedAt, DecidedBy and Detail when,
	// by whom and why it left waiting.
	StartRequest string
	DecidedAt    time.Time
	DecidedBy    string
	// DecidedByClient and DecidedOwnHand are the grant that decided it (#1656): the client it acted
	// through (webauth.Grant.Client) and whether it was its owner's own hand, billet's record;
	// empty for a request not yet decided or decided before billet kept one, which is
	// could-not-tell.
	DecidedByClient string
	DecidedOwnHand  bool
	Detail          string
}

// MaxClientName bounds the client's name a request records.
const MaxClientName = 100

// ClientName is name as a request records it: printable, one line, at most MaxClientName bytes
// of whole runes, "an MCP client" where nothing printable is left. It is the client's own claim.
func ClientName(name string) string {
	clean := strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}

		return r
	}, strings.TrimSpace(name))

	for len(clean) > MaxClientName {
		_, size := utf8.DecodeLastRuneInString(clean)
		clean = clean[:len(clean)-size]
	}

	if strings.TrimSpace(clean) == "" {
		return "an MCP client"
	}

	return clean
}
