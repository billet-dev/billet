package api

import (
	"context"
	"net/http"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/webauth"
)

// The alerts' bounds: how many notices one answer names, and how many times a person asks a
// minute.
const (
	alertNoticesShown = 100
	alertsPerMinute   = 60
)

// Alerts is where the API reads the deployment's alert rules (#537): those its configuration
// names, each with its mute, and the rows (one a destination) of the newest notices admit says
// the caller may see, at most notices of them, each whole, newest first, each with the
// repository of the job it is about.
type Alerts interface {
	Read(ctx context.Context, admit func(alloc.JobRepository) bool, notices int) ([]AlertRuleSource, []AlertNoticeSource,
		error)
}

// AlertRuleSource is one rule as the configuration names it, with its mute.
type AlertRuleSource struct {
	Name       string
	Match      AlertMatch
	Conditions AlertConditions
	InARow     int
	Cooldown   string
	MutedUntil time.Time
}

// AlertNoticeSource is one notice a rule owed one destination, and until when its job's failed
// VM is held, zero for one not held.
type AlertNoticeSource struct {
	Rule, Lease, Condition, State, Repository string
	CreatedAt, SettledAt, HeldUntil           time.Time
	// Admission is what a reader is admitted to the notice's job by (#519).
	Admission alloc.JobRepository
}

// AlertsResponse is the deployment's alert rules and the newest notices, as a person who may
// see some of its repositories is shown them: every rule by its name and what it fires on, its
// match only where every repository it could name is one they may see, and only the notices
// about jobs they may see. Nothing of where a notice was sent, or why one failed, is shown.
type AlertsResponse struct {
	Rules []AlertRule `json:"rules"`
	// Notices are the newest about jobs the caller may see, at most a hundred: what another
	// repository holds bounds nothing of theirs.
	Notices []AlertNotice `json:"notices"`
}

// AlertRule is one rule.
type AlertRule struct {
	Name       string          `json:"name"`
	Conditions AlertConditions `json:"conditions"`
	// InARow is how many of a job's runs in a row hit before it fires; Cooldown how long it
	// then stays quiet about that job, a Go duration, empty for the default.
	InARow   int    `json:"in_a_row"`
	Cooldown string `json:"cooldown"`
	// Match is which jobs the rule is about, each field a pattern with * and ?, empty
	// matching all; null unless every repository it could name is one the caller may see: any
	// under an owner they see whole, or the one repository they see that it names exactly.
	Match *AlertMatch `json:"match"`
	// MutedUntil is when an operator's mute ends, RFC 3339 in UTC; empty when it is not muted.
	MutedUntil string `json:"muted_until"`
}

// AlertMatch is which jobs a rule is about.
type AlertMatch struct {
	Repository string `json:"repository"`
	Workflow   string `json:"workflow"`
	Job        string `json:"job"`
	Step       string `json:"step"`
	Branch     string `json:"branch"`
	Tier       string `json:"tier"`
}

// AlertConditions is what a rule fires on: a job that failed, was cancelled, was disrupted by
// billet or stranded, or ran or waited past a duration (a Go duration, empty for none).
type AlertConditions struct {
	Failed            bool   `json:"failed"`
	Cancelled         bool   `json:"cancelled"`
	Disrupted         bool   `json:"disrupted"`
	Stranded          bool   `json:"stranded"`
	RunningLongerThan string `json:"running_longer_than"`
	WaitedLongerThan  string `json:"waited_longer_than"`
}

// AlertNoticeState is what became of a notice (internal/alloc's AlertNoticeStates, which a test holds this
// set to).
type AlertNoticeState string

// What became of a notice.
const (
	NoticePending   AlertNoticeState = "pending"
	NoticeDelivered AlertNoticeState = "delivered"
	NoticeFailed    AlertNoticeState = "failed"
)

// AlertNotice is what one rule told about one job on one condition, to every destination it
// names: pending while one is still owed, failed where one was given up on, delivered once
// every one was. At is when it was first owed and SettledAt when the last was settled, empty
// while one is pending; both RFC 3339 in UTC.
type AlertNotice struct {
	Rule      string           `json:"rule"`
	Lease     string           `json:"lease"`
	Condition string           `json:"condition"`
	State     AlertNoticeState `json:"state"`
	At        string           `json:"at"`
	SettledAt string           `json:"settled_at"`
	// HeldUntil is when the hold of the job's failed VM ends (its tier's debug.hold_on_failure),
	// RFC 3339 in UTC, on a tier that opens a terminal in a browser (debug.ssh), so the person
	// who triggered its run can open one in it meanwhile; empty for a VM not held, or held on a
	// tier that offers its operator alone a terminal. Whether this person may open one is the
	// terminal's own to say.
	HeldUntil string `json:"held_until"`
}

var (
	refuseAlertsNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane has no alert rules"}
	refuseAlertsTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"too many reads of the alerts just now; try again in a minute"}
)

// alertsReader is the alerts' source and a person's reads of it a minute.
type alertsReader struct {
	alerts Alerts
	people perPerson
}

// WithAlerts reads the deployment's alert rules from al (#537).
func WithAlerts(al Alerts) Option {
	return func(a *API) {
		a.alerts = &alertsReader{alerts: al, people: perPerson{now: a.now, span: time.Minute, limit: alertsPerMinute}}
	}
}

// alertsRead answers the deployment's alert rules and the newest notices, as the grant may see
// them. It changes nothing: a mute is an operator's, on the control plane's host.
func (a *API) alertsRead(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	if a.alerts == nil {
		a.writeRefusal(w, refuseAlertsNotOffered)

		return
	}
	if len(r.URL.Query()) != 0 {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "the alerts take no parameter")

		return
	}
	if !a.alerts.people.take(personKey(g)) {
		a.writeRefusal(w, refuseAlertsTooMany)

		return
	}

	scope := g.Scope()
	rules, notices, err := a.alerts.alerts.Read(r.Context(), a.admitJobs(g), alertNoticesShown)
	if err != nil {
		WriteError(w, http.StatusServiceUnavailable, CodeUnavailable, "the alerts could not be read; try again")

		return
	}

	now := a.now()
	out := AlertsResponse{Rules: make([]AlertRule, 0, len(rules)), Notices: []AlertNotice{}}
	for i := range rules {
		out.Rules = append(out.Rules, alertRuleFor(&rules[i], scope, now))
	}

	out.Notices = noticesFor(notices, a.admitJobs(g))

	WriteJSON(w, http.StatusOK, out)
}

func alertRuleFor(s *AlertRuleSource, scope webauth.Scope, now time.Time) AlertRule {
	out := AlertRule{Name: s.Name, Conditions: s.Conditions, InARow: s.InARow, Cooldown: s.Cooldown}
	if repositoriesWithin(s.Match.Repository, scope) {
		m := s.Match
		out.Match = &m
	}
	// A MUTE PAST ITS END IS NOT ONE.
	if now.Before(s.MutedUntil) {
		out.MutedUntil = s.MutedUntil.UTC().Format(time.RFC3339)
	}

	return out
}

// repositoriesWithin says every repository a rule's repository pattern could name is one the
// scope sees, which is Sees read of the pattern as a name: any name under an owner the scope
// sees whole, or the one repository it sees that the pattern names exactly, since no
// repository it sees is named with a wildcard. An empty pattern names every repository and is
// seen by nobody, and so is any other.
func repositoriesWithin(pattern string, scope webauth.Scope) bool {
	return scope.Sees(pattern)
}

// noticesFor is the notices of the jobs the scope sees, newest first, each rule's word on one
// job's condition once whatever the destinations it was owed to, at most alertNoticesShown.
func noticesFor(rows []AlertNoticeSource, admit func(alloc.JobRepository) bool) []AlertNotice {
	type key struct{ rule, lease, condition string }

	byKey := map[key]*AlertNotice{}
	var order []key

	for i := range rows {
		r := &rows[i]
		if !admit(r.Admission) {
			continue
		}

		k := key{r.Rule, r.Lease, r.Condition}
		n, ok := byKey[k]
		if !ok {
			if len(order) == alertNoticesShown {
				continue
			}
			n = &AlertNotice{Rule: r.Rule, Lease: r.Lease, Condition: r.Condition, State: AlertNoticeState(r.State),
				At: stampOf(r.CreatedAt), SettledAt: stampOf(r.SettledAt), HeldUntil: stampOf(r.HeldUntil)}
			byKey[k] = n
			order = append(order, k)

			continue
		}

		n.State = AlertNoticeState(worseNotice(string(n.State), r.State))
		// A HOLD ANY OF A NOTICE'S ROWS CARRIES IS ITS JOB'S: every row is the one lease's.
		if held := stampOf(r.HeldUntil); held > n.HeldUntil {
			n.HeldUntil = held
		}
		if at := stampOf(r.CreatedAt); at != "" && (n.At == "" || at < n.At) {
			n.At = at
		}
		if settled := stampOf(r.SettledAt); settled > n.SettledAt {
			n.SettledAt = settled
		}
	}

	out := make([]AlertNotice, 0, len(order))
	for _, k := range order {
		n := byKey[k]
		if n.State == "pending" {
			n.SettledAt = ""
		}
		out = append(out, *n)
	}

	return out
}

// worseNotice is the state a notice owed to two destinations is said in: pending while either
// is, else failed where either was given up on, else delivered. A word the outbox does not
// use is said as it is.
func worseNotice(a, b string) string {
	rank := map[string]int{"delivered": 0, "failed": 1, "pending": 2}
	ra, okA := rank[a]
	rb, okB := rank[b]

	switch {
	case !okA:
		return a
	case !okB:
		return b
	case rb > ra:
		return b
	default:
		return a
	}
}

func stampOf(t time.Time) string {
	if t.IsZero() {
		return ""
	}

	return t.UTC().Format(time.RFC3339)
}
