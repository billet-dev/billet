package alerts

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// The conditions of a deployment that stops its host when idle and missed something for it
// (#2256).
const (
	// WakeFailed is a scheduled wake that could not start the host.
	WakeFailed Condition = "wake-failed"
	// KeepAlivesLate is keep-alive slots that were overdue when the control plane started again.
	KeepAlivesLate Condition = "keep-alives-late"
)

// IdleMissedNotice is what a destination is told of what an idle deployment's host missed.
//
// ITS OWN TYPE, BESIDE Notice, as WorkspaceIdleNotice is and for the same reason, under the same
// rule: a field is added, never renamed.
type IdleMissedNotice struct {
	Version   int       `json:"billet_alert"`
	Condition Condition `json:"condition"`
	// Missed is how many wakes or slots.
	Missed int64 `json:"missed"`
	// DueAt is when the wake, or the earliest slot, was due, RFC 3339, "" where it is not known.
	DueAt string `json:"due_at"`
	// Schedule and ErrorCode are a failed wake's: its schedule's name, and the code AWS gave.
	Schedule  string    `json:"schedule"`
	ErrorCode string    `json:"error_code"`
	FiredAt   time.Time `json:"fired_at"`
}

// NewWakeFailedNotice is what is said of the wake schedule names, due at due, which AWS refused
// with code.
func NewWakeFailedNotice(schedule string, due time.Time, code string, now time.Time) IdleMissedNotice {
	return IdleMissedNotice{Version: NoticeVersion, Condition: WakeFailed, Missed: 1, DueAt: dueAt(due),
		Schedule: schedule, ErrorCode: code, FiredAt: now.UTC()}
}

// NewKeepAlivesLateNotice is what is said of missed keep-alive slots, the earliest due at due.
func NewKeepAlivesLateNotice(missed int64, due, now time.Time) IdleMissedNotice {
	return IdleMissedNotice{Version: NoticeVersion, Condition: KeepAlivesLate, Missed: missed, DueAt: dueAt(due),
		FiredAt: now.UTC()}
}

func dueAt(t time.Time) string {
	if t.IsZero() {
		return ""
	}

	return t.UTC().Format(time.RFC3339)
}

// Render is the body of the request a destination of this kind is sent.
func (n *IdleMissedNotice) Render(kind config.AlertDestinationKind) ([]byte, error) {
	body := any(n)
	if kind == config.AlertSlack {
		body = map[string]string{"text": n.slackText()}
	}

	out, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("alerts: render an idle deployment's notice: %w", err)
	}

	return out, nil
}

// slackText is the notice as a person reads it in a channel.
func (n *IdleMissedNotice) slackText() string {
	due := n.DueAt
	if due == "" {
		due = "a time its record does not say"
	}

	if n.Condition == KeepAlivesLate {
		return fmt.Sprintf("billet: %d browser keep-alive slot(s) were overdue when the control plane started again, "+
			"the earliest due at %s", n.Missed, due)
	}

	code := ""
	if n.ErrorCode != "" {
		code = " (" + slackEscape(n.ErrorCode) + ")"
	}

	return fmt.Sprintf("billet: the scheduled wake %s, due at %s, could not start this deployment's host%s",
		slackEscape(n.Schedule), due, code)
}
