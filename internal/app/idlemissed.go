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
	// idle stop is begun with a slot due only where the deployment's cap holds it, which the stop records
	// itself (alloc.BeginIdleStop).
	idleServedEvery = 5 * time.Minute
	// idleQueueEvery is how often the dead-letter queue is read. A read that follows a start or a read
	// that failed is confirmed by another after idleServedEvery, since a message received and not
	// deleted is hidden from it for idleQueueHide.
	idleQueueEvery = time.Hour
	// idleQueueWait is how long one receive waits for a message, which makes SQS ask every server
	// that could hold one, and idleQueueHide how long what it answers is hidden from the next.
	idleQueueWait = 10 * time.Second
	idleQueueHide = 2 * time.Minute
	// idleQueueReceives bounds one read of the queue, which idleQueueHide does in time: past it what
	// the read left is answered again, and the control plane has said nothing of running meanwhile.
	idleQueueReceives = 1000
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
	RecordLateKeepAlives(ctx context.Context, upto time.Time, lateAfter time.Duration,
		notices func(late alloc.IdleMissed) ([]alloc.AlertNotice, error)) (alloc.IdleMissed, error)
	KeepAlivesServed(ctx context.Context) error
	RecordedIdleStop(ctx context.Context) (alloc.IdleStop, bool, error)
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
	// group and wakeRe are the schedules this deployment writes, account the one it writes them
	// in: another's in the queue is left.
	group, account string
	wakeRe         *regexp.Regexp
	// keepAlives says this control plane fires keep-alives, and began is when it began to.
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

// newIdleMissed is what cfg's deployment, whose control plane began at began, looks for.
func newIdleMissed(cfg *config.Config, ledger idleMissedLedger, began time.Time, log *slog.Logger) (*idleMissed, error) {
	wake := cfg.Server.IdleStop.Wake

	m := &idleMissed{ledger: ledger, group: wake.Group, wakeRe: idleWakeNames(wake.Prefix), began: began,
		keepAlives: cfg.Server.Browsers.Contexts != nil && cfg.Server.Browsers.Contexts.KeepAlive != nil,
		now:        time.Now, sleep: sleepCtx, log: log}

	// ITS WAKE ROLE'S ACCOUNT, which Scheduler requires to be the schedule's.
	if parts := strings.Split(wake.Role, ":"); len(parts) > 4 {
		m.account = parts[4]
	}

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
		counted, readBefore bool
		nextRead            time.Time
	)

	for {
		wait := idleServedEvery

		// NOT WHILE A STOP IS RECORDED: one an earlier process left is settled first, and one of this
		// process's may be past its last look at what is owed. The ledger refuses it too.
		if _, stopping, err := m.ledger.RecordedIdleStop(ctx); err != nil || stopping {
			if err != nil && ctx.Err() == nil {
				m.log.Warn("could not read whether an idle stop is recorded; trying again", "error", err)
			}

			wait = idleEvery
		} else {
			if m.keepAlives {
				counted = counted || m.countLate(ctx)
				if counted {
					m.served(ctx)
				}
			}

			if !m.now().Before(nextRead) {
				read := m.readQueue(ctx)
				if read && readBefore {
					nextRead = m.now().Add(idleQueueEvery)
				}

				readBefore = read
			}
		}

		if err := m.sleep(ctx, wait); err != nil {
			return
		}
	}
}

// served records that this control plane runs: NEVER BEFORE THE LATE SLOTS ARE COUNTED, which it
// would hide.
func (m *idleMissed) served(ctx context.Context) {
	// A STOP BEGUN SINCE run looked says so itself (alloc.BeginIdleStop).
	if err := m.ledger.KeepAlivesServed(ctx); err != nil && ctx.Err() == nil &&
		!errors.Is(err, alloc.ErrIdleStopUnderWay) {
		m.log.Warn("could not record that keep-alives are served; trying again", "error", err)
	}
}

// countLate records the slots this process found late, answering whether it could.
func (m *idleMissed) countLate(ctx context.Context) bool {
	late, err := m.ledger.RecordLateKeepAlives(ctx, m.began.Add(-idleLateAfter), idleLateAfter,
		func(late alloc.IdleMissed) ([]alloc.AlertNotice, error) {
			return m.notices(alerts.NewKeepAlivesLateNotice(late.Missed, late.DueAt, m.now()))
		})
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, alloc.ErrIdleStopUnderWay) {
			m.log.Warn("could not count the keep-alive slots overdue as the control plane began; trying again",
				"error", err)
		}

		return false
	}

	if late.Missed > 0 {
		m.log.Warn("keep-alive slots were overdue when this control plane began", "slots", late.Missed, "earliest",
			late.DueAt)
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
	// A STOP BEGUN MEANWHILE says nothing of the queue: its messages wait there for a later read.
	if ctx.Err() != nil || errors.Is(err, alloc.ErrIdleStopUnderWay) {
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
	ctx, cancel := context.WithTimeout(ctx, idleQueueHide)
	defer cancel()

	others := 0

	// ONE THAT COULD NOT BE RECORDED OR DELETED KEEPS NO OTHER FROM BEING READ: the read goes on, and
	// is not one that reached its end.
	var failed error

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

			return failed
		}

		for _, message := range messages {
			schedule, ok := m.wakeOf(message.Attributes["SCHEDULE_ARN"])
			if !ok {
				others++

				continue
			}

			switch err := m.recordFailed(ctx, schedule, message); {
			case err == nil:
			case ctx.Err() != nil || errors.Is(err, alloc.ErrIdleStopUnderWay):
				return err
			case failed == nil:
				failed = err
			}
		}
	}

	return errors.Join(failed, errors.New("the queue did not come to its end within one read"))
}

// wakeOf is the name of the schedule arn names, where it is one an idle stop of this deployment
// wrote in its group. EventBridge Scheduler's documentation shows the attribute with no group
// (read 2026-12-22), so an ARN that names none is judged by its name.
func (m *idleMissed) wakeOf(arn string) (string, bool) {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[2] != "scheduler" || parts[4] != m.account {
		return "", false
	}

	path, ok := strings.CutPrefix(parts[5], "schedule/")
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
