package app

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alerts"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awssqs"
	"github.com/billet-dev/billet/internal/config"
)

// The bounds of what an idle deployment's control plane looks for once it runs again (#2256).
const (
	// idleLateAfter is how late a keep-alive slot is before it counts as missed: a wake comes
	// idlestop's lead before its due work, so a slot a wake served is never this late.
	idleLateAfter = 5 * time.Minute
	// idleServedEvery is how often the control plane records that it runs, so a slot that waits for
	// room or the window while it does is not taken for one that came due while it was down. An
	// idle stop is never begun with a slot due or nearly so, so what a stop leaves unrecorded holds none.
	idleServedEvery = 5 * time.Minute
	// idleQueueEvery is how often the dead-letter queue is read: at every start, and then again,
	// since a message an earlier process received and did not delete is hidden from that first
	// read. One that failed is read again after idleServedEvery.
	idleQueueEvery = time.Hour
	// idleQueueWait is how long one receive waits for a message, which makes SQS ask every server
	// that could hold one, and idleQueueHide how long what it answers is hidden from the next.
	idleQueueWait = 10 * time.Second
	idleQueueHide = 2 * time.Minute
	// idleQueueReceives bounds one read of the queue.
	idleQueueReceives = 20
)

// wakeQueue is the dead-letter queue failed wakes land in (awssqs).
type wakeQueue interface {
	Receive(ctx context.Context, wait, hide time.Duration) ([]awssqs.Message, error)
	Delete(ctx context.Context, receipt string) error
}

// idleMissedLedger is where what was missed is recorded.
type idleMissedLedger interface {
	RecordFailedWake(ctx context.Context, schedule string, due time.Time, code string, notices []alloc.AlertNotice,
	) (bool, error)
	RecordLateKeepAlives(ctx context.Context, since, upto time.Time,
		notices func(late alloc.IdleMissed) ([]alloc.AlertNotice, error)) (alloc.IdleMissed, error)
	KeepAlivesServed(ctx context.Context) error
	RecordWakeQueueRead(ctx context.Context, read bool) error
}

// idleMissed finds what a deployment missed while its host was stopped (#2256): the wakes that
// could not start it, from the queue EventBridge Scheduler leaves them in, and the keep-alive
// slots that came due meanwhile. Each is recorded once, with a notice owed to every destination
// of server.alerts, and shown by billet status. Only the controller runs it.
type idleMissed struct {
	ledger idleMissedLedger
	// queue is nil where wake.dead_letter is not set.
	queue wakeQueue
	// group and wakeRe are the schedules this deployment writes: another's in the queue is left.
	group  string
	wakeRe *regexp.Regexp
	// keepAlives says this control plane fires keep-alives, and began is before it fired any.
	keepAlives bool
	began      time.Time
	// destinations are server.alerts', each told of everything found.
	destinations []config.AlertDestination
	now          func() time.Time
	sleep        func(ctx context.Context, d time.Duration) error
	log          *slog.Logger
	// saidOthers is whether messages that are not this deployment's were said.
	saidOthers bool
}

// newIdleMissed is what cfg's deployment looks for; began is before its keep-alives' first pass.
func newIdleMissed(cfg *config.Config, ledger idleMissedLedger, began time.Time, log *slog.Logger) (*idleMissed, error) {
	wake := cfg.Server.IdleStop.Wake

	m := &idleMissed{ledger: ledger, group: wake.Group, wakeRe: idleWakeNames(wake.Prefix), began: began,
		keepAlives: cfg.Server.Browsers.Contexts != nil && cfg.Server.Browsers.Contexts.KeepAlive != nil,
		now:        time.Now, sleep: sleepCtx, log: log}

	if m.group == "" {
		m.group = "default"
	}

	if cfg.Server.Alerts != nil {
		m.destinations = cfg.Server.Alerts.Destinations
	}

	if wake.DeadLetter != "" {
		queue, err := awssqs.New(wake.DeadLetter, awscreds.Default())
		if err != nil {
			return nil, err
		}

		m.queue = queue
	}

	return m, nil
}

// idleWakeNames matches the name of a schedule an idle stop wrote under prefix, and no other.
func idleWakeNames(prefix string) *regexp.Regexp {
	return regexp.MustCompile(`^` + regexp.QuoteMeta(prefix) + `-[0-9]{20}$`)
}

// run counts the late slots until they are recorded and then that this control plane runs, and
// reads the queue every idleQueueEvery, until ctx ends.
func (m *idleMissed) run(ctx context.Context) {
	var (
		counted  bool
		nextRead time.Time
	)

	for {
		switch {
		case !m.keepAlives:
		case !counted:
			counted = m.countLate(ctx)
		default:
			// NEVER BEFORE THE LATE ONES ARE COUNTED, which it would hide.
			if err := m.ledger.KeepAlivesServed(ctx); err != nil && ctx.Err() == nil {
				m.log.Warn("could not record that keep-alives are served; trying again", "error", err)
			}
		}

		if !m.now().Before(nextRead) && m.readQueue(ctx) {
			nextRead = m.now().Add(idleQueueEvery)
		}

		if err := m.sleep(ctx, idleServedEvery); err != nil {
			return
		}
	}
}

// countLate records the slots this process found late, answering whether it could.
func (m *idleMissed) countLate(ctx context.Context) bool {
	late, err := m.ledger.RecordLateKeepAlives(ctx, m.began, m.began.Add(-idleLateAfter),
		func(late alloc.IdleMissed) ([]alloc.AlertNotice, error) {
			return m.notices(alerts.NewKeepAlivesLateNotice(late.Missed, late.DueAt, m.now()))
		})
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("could not count the keep-alive slots that came due while the control plane was down; "+
				"trying again", "error", err)
		}

		return false
	}

	if late.Missed > 0 {
		m.log.Warn("keep-alive slots came due while the control plane was down, and run late", "slots", late.Missed,
			"earliest", late.DueAt)
	}

	return true
}

// readQueue reads the dead-letter queue to its end, recording each failed wake before its
// message is deleted, and answers whether it reached it. The queue's own failure is recorded, so
// billet status says it could not tell.
func (m *idleMissed) readQueue(ctx context.Context) bool {
	if m.queue == nil {
		return true
	}

	err := m.drainQueue(ctx)
	if ctx.Err() != nil {
		return false
	}

	if err != nil {
		m.log.Warn("could not read the queue failed wakes land in, so a wake that failed may be unsaid; trying again",
			"error", err)
	}

	if recordErr := m.ledger.RecordWakeQueueRead(ctx, err == nil); recordErr != nil {
		m.log.Warn("could not record how the read of the queue failed wakes land in went", "error", recordErr)

		return false
	}

	return err == nil
}

func (m *idleMissed) drainQueue(ctx context.Context) error {
	others := 0

	for range idleQueueReceives {
		messages, err := m.queue.Receive(ctx, idleQueueWait, idleQueueHide)
		if err != nil {
			return err
		}

		if len(messages) == 0 {
			if others > 0 && !m.saidOthers {
				m.saidOthers = true
				m.log.Warn("the queue failed wakes land in holds messages that are not of this deployment's wakes; they "+
					"are left there", "messages", others)
			}

			return nil
		}

		for _, message := range messages {
			schedule, ok := m.wakeOf(message.Attributes["SCHEDULE_ARN"])
			if !ok {
				others++

				continue
			}

			if err := m.recordFailed(ctx, schedule, message); err != nil {
				return err
			}
		}
	}

	return errors.New("the queue did not come to its end within one read")
}

// wakeOf is the name of the schedule arn names, where it is one an idle stop of this deployment
// wrote in its group. EventBridge Scheduler's documentation shows the attribute with no group
// (read 2026-12-22), so an ARN that names none is judged by its name.
func (m *idleMissed) wakeOf(arn string) (string, bool) {
	_, path, ok := strings.Cut(arn, ":schedule/")
	if !ok {
		return "", false
	}

	name := path
	if group, rest, ok := strings.Cut(path, "/"); ok {
		if group != m.group {
			return "", false
		}

		name = rest
	}

	return name, m.wakeRe.MatchString(name)
}

// wakeErrorRe is an AWS error code billet repeats; anything else is said as none.
var wakeErrorRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{0,127}$`)

// recordFailed records the wake a message says could not start the host, and deletes the
// message only then: one recorded already is deleted again.
func (m *idleMissed) recordFailed(ctx context.Context, schedule string, message awssqs.Message) error {
	// A TIME THAT IS NOT ONE IS NOT SAID, never a wake left unsaid for it.
	due, err := time.Parse(time.RFC3339, message.Attributes["SCHEDULED_TIME"])
	if err != nil {
		due = time.Time{}
	}

	code := message.Attributes["ERROR_CODE"]
	if !wakeErrorRe.MatchString(code) {
		code = ""
	}

	notices, err := m.notices(alerts.NewWakeFailedNotice(schedule, due, code, m.now()))
	if err != nil {
		return err
	}

	recorded, err := m.ledger.RecordFailedWake(ctx, schedule, due, code, notices)
	if err != nil {
		return err
	}

	if recorded {
		m.log.Error("a scheduled wake could not start this deployment's host", "schedule", schedule, "due", due,
			"code", code)
	}

	return m.queue.Delete(ctx, message.Receipt)
}

// notices is notice as each destination is owed it.
func (m *idleMissed) notices(notice alerts.IdleMissedNotice) ([]alloc.AlertNotice, error) {
	out := make([]alloc.AlertNotice, 0, len(m.destinations))

	for i := range m.destinations {
		body, err := notice.Render(m.destinations[i].Kind)
		if err != nil {
			return nil, err
		}

		out = append(out, alloc.AlertNotice{Destination: m.destinations[i].Name, Payload: body})
	}

	return out, nil
}
