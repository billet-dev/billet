package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/awssqs"
	"github.com/billet-dev/billet/internal/config"
)

const (
	aWake    = "dev-wake-00001766400000000000"
	wakesARN = "arn:aws:scheduler:us-west-2:123456789012:schedule/"
)

// missedRig is an idleMissed over a queue and a ledger that keep what they were asked, in order.
type missedRig struct {
	m      *idleMissed
	log    bytes.Buffer
	now    time.Time
	events []string
	queue  []awssqs.Message
	// hidden is what a receive answered and no delete took.
	hidden []awssqs.Message
	notice map[string]string

	receiveErr, recordErr, lateErr error
	// deleteErr refuses the first message's delete, and stopping is how many passes a stop is
	// recorded for.
	deleteErr error
	stopping  int
	// stopErr, servedErr and readErr refuse the ledger's reads of a stop and its two records.
	stopErr, servedErr, readErr error
	late                        alloc.IdleMissed
	// passes is how many of run's waits are let by, and waits what each was.
	passes int
	waits  []time.Duration
}

func newMissedRig(t *testing.T) *missedRig {
	t.Helper()

	r := &missedRig{now: time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC), notice: map[string]string{}}

	cfg := &config.Config{Server: &config.ServerConfig{
		IdleStop: &config.IdleStopConfig{Wake: &config.IdleStopWakeConfig{Prefix: "dev-wake", Group: "dev",
			Role: "arn:aws:iam::123456789012:role/wake", DeadLetter: "arn:aws:sqs:us-west-2:123456789012:dev-wake-dlq"}},
		Browsers: &config.BrowsersConfig{Contexts: &config.BrowserContextsConfig{KeepAlive: &config.BrowserKeepAliveConfig{}}},
		Alerts: &config.AlertsConfig{Destinations: []config.AlertDestination{{Name: "oncall", Kind: config.AlertSlack},
			{Name: "pager", Kind: config.AlertWebhook}}},
	}}

	m, err := newIdleMissed(cfg, r, r.now, slog.New(slog.NewTextHandler(&r.log, nil)))
	if err != nil {
		t.Fatalf("newIdleMissed: %v", err)
	}

	if m.queue == nil {
		t.Fatal("a configured dead-letter queue is not read")
	}

	m.queue, m.now = r, func() time.Time { return r.now }
	m.sleep = func(_ context.Context, d time.Duration) error {
		r.waits = append(r.waits, d)
		r.now = r.now.Add(d)

		r.passes--
		if r.passes <= 0 {
			return context.Canceled
		}

		return nil
	}
	r.m = m

	return r
}

func (r *missedRig) Receive(ctx context.Context, _, hide time.Duration) ([]awssqs.Message, error) {
	r.events = append(r.events, "receive")

	// WITHIN WHAT ITS MESSAGES ARE HIDDEN FOR, past which a read would never end.
	if by, ok := ctx.Deadline(); !ok || time.Until(by) > hide {
		return nil, errors.New("a receive is not bounded by what it hides")
	}

	if r.receiveErr != nil {
		return nil, r.receiveErr
	}

	n := min(len(r.queue), awssqs.MaxMessages)
	out := r.queue[:n]
	r.queue, r.hidden = r.queue[n:], append(r.hidden, out...)

	return out, nil
}

func (r *missedRig) Delete(_ context.Context, receipt string) error {
	r.events = append(r.events, "delete "+receipt)

	if err := r.deleteErr; err != nil {
		r.deleteErr = nil

		return err
	}

	r.hidden = slices.DeleteFunc(slices.Clone(r.hidden), func(m awssqs.Message) bool { return m.Receipt == receipt })

	return nil
}

func (r *missedRig) RecordFailedWake(_ context.Context, schedule string, due time.Time, code string,
	notices []alloc.AlertNotice,
) (bool, error) {
	if r.recordErr != nil {
		return false, r.recordErr
	}

	r.events = append(r.events, fmt.Sprintf("record %s %d %q", schedule, due.Unix(), code))
	r.keep(notices)

	return true, nil
}

func (r *missedRig) keep(notices []alloc.AlertNotice) {
	for _, n := range notices {
		r.notice[n.Destination] = string(n.Payload)
	}
}

func (r *missedRig) RecordLateKeepAlives(_ context.Context, upto time.Time, lateAfter time.Duration,
	notices func(late alloc.IdleMissed) ([]alloc.AlertNotice, error),
) (alloc.IdleMissed, error) {
	r.events = append(r.events, fmt.Sprintf("late up to %s before by %s", r.m.began.Sub(upto), lateAfter))

	if r.lateErr != nil {
		err := r.lateErr
		r.lateErr = nil

		return alloc.IdleMissed{}, err
	}

	owed, err := notices(r.late)
	r.keep(owed)

	return r.late, err
}

func (r *missedRig) KeepAlivesServed(context.Context) error {
	r.events = append(r.events, "served")

	return r.servedErr
}

func (r *missedRig) RecordedIdleStop(context.Context) (alloc.IdleStop, bool, error) {
	r.stopping--

	return alloc.IdleStop{}, r.stopping >= 0, r.stopErr
}

func (r *missedRig) RecordWakeQueueRead(_ context.Context, read bool) error {
	r.events = append(r.events, fmt.Sprintf("queue read %t", read))

	return r.readErr
}

func failedWake(receipt, arn, at, code string) awssqs.Message {
	return awssqs.Message{Receipt: receipt, Attributes: map[string]string{"SCHEDULE_ARN": arn, "SCHEDULED_TIME": at,
		"ERROR_CODE": code}}
}

// A FAILED WAKE IS RECORDED BEFORE ITS MESSAGE IS DELETED, AND ANOTHER'S IS LEFT (#2256): the queue
// is read to its end, a wake named with or without its group is this deployment's by the name only
// an idle stop writes, a time or a code that is not one is said as none, and every destination is
// owed a notice in its own kind.
func TestAFailedWakeIsRecordedBeforeItsMessageGoes(t *testing.T) {
	r := newMissedRig(t)
	other := "dev-wake-00001766400000000001"

	r.queue = []awssqs.Message{
		failedWake("r-1", wakesARN+"dev/"+aWake, "2025-12-22T10:40:00Z", "UnauthorizedOperation"),
		failedWake("another-group", wakesARN+"prod/"+aWake, "2025-12-22T10:40:00Z", ""),
		failedWake("another-name", wakesARN+"dev/dev-wake-nightly", "2025-12-22T10:40:00Z", ""),
		failedWake("longer-name", wakesARN+"dev/x-"+aWake, "2025-12-22T10:40:00Z", ""),
		failedWake("more-digits", wakesARN+"dev/"+aWake+"1", "2025-12-22T10:40:00Z", ""),
		failedWake("another-account", "arn:aws:scheduler:us-west-2:210987654321:schedule/dev/"+aWake, "", ""),
		failedWake("another-service", "arn:aws:events:us-west-2:123456789012:schedule/dev/"+aWake, "", ""),
		failedWake("no-arn", "x:schedule/dev/"+aWake, "", ""),
		failedWake("another-kind", "arn:aws:scheduler:us-west-2:123456789012:schedule-group/"+aWake, "", ""),
		{Receipt: "no-attributes"},
		failedWake("r-2", wakesARN+other, "yesterday", "<script>"),
	}

	if !r.m.readQueue(t.Context()) {
		t.Fatalf("the queue was not read to its end:\n%s", r.log.String())
	}

	want := []string{"receive", "record " + aWake + ` 1766400000 "UnauthorizedOperation"`, "delete r-1",
		"receive", "record " + other + fmt.Sprintf(" %d", time.Time{}.Unix()) + ` ""`, "delete r-2", "receive", "queue read true"}
	if !slices.Equal(r.events, want) {
		t.Errorf("did\n%s\nwant\n%s", strings.Join(r.events, "\n"), strings.Join(want, "\n"))
	}

	if len(r.hidden) != 9 {
		t.Errorf("%d messages of others are left, not 9", len(r.hidden))
	}

	if !strings.HasPrefix(r.notice["oncall"], `{"text":"billet: the scheduled wake `+other) ||
		!strings.HasPrefix(r.notice["pager"], `{"billet_alert":1,"condition":"wake-failed"`) {
		t.Errorf("owed %v", r.notice)
	}

	if s := r.log.String(); strings.Contains(s, "script") || !strings.Contains(s, "messages=9") {
		t.Errorf("said %s", s)
	}
}

// A WAKE THAT COULD NOT BE RECORDED KEEPS ITS MESSAGE, and a queue that could not be read, or did
// not end, is recorded as one that could not, never as read.
func TestAQueueNotReadToItsEndIsSaid(t *testing.T) {
	for name, tc := range map[string]func(r *missedRig){
		"the ledger refuses": func(r *missedRig) {
			r.queue = []awssqs.Message{failedWake("r-1", wakesARN+"dev/"+aWake, "", "")}
			r.recordErr = errors.New("ledger")
		},
		"the queue refuses": func(r *missedRig) { r.receiveErr = errors.New("AccessDenied") },
		"the queue never ends": func(r *missedRig) {
			for range idleQueueReceives*awssqs.MaxMessages + 1 {
				r.queue = append(r.queue, awssqs.Message{Receipt: "other"})
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newMissedRig(t)
			tc(r)

			if r.m.readQueue(t.Context()) || r.events[len(r.events)-1] != "queue read false" {
				t.Errorf("did %s", strings.Join(r.events, ", "))
			}

			if slices.ContainsFunc(r.events, func(e string) bool { return strings.HasPrefix(e, "delete") }) {
				t.Errorf("deleted a message: %s", strings.Join(r.events, ", "))
			}
		})
	}
}

// ONE MESSAGE THAT CANNOT BE DELETED KEEPS NO OTHER FROM BEING READ, and the read is not one that
// reached its end; and a stop begun meanwhile ends the read, recording nothing of the queue.
func TestOneMessageStopsNoOther(t *testing.T) {
	second := "dev-wake-00001766400000000001"
	two := []awssqs.Message{failedWake("r-1", wakesARN+"dev/"+aWake, "", ""), failedWake("r-2", wakesARN+"dev/"+second, "", "")}

	r := newMissedRig(t)
	r.queue, r.deleteErr = two, errors.New("AccessDenied")

	if r.m.readQueue(t.Context()) || !slices.Contains(r.events, "delete r-2") ||
		r.events[len(r.events)-1] != "queue read false" {
		t.Errorf("did %s", strings.Join(r.events, ", "))
	}

	r = newMissedRig(t)
	r.queue, r.recordErr = two, alloc.ErrIdleStopUnderWay

	if r.m.readQueue(t.Context()) || !slices.Equal(r.events, []string{"receive"}) {
		t.Errorf("with a stop under way, did %s", strings.Join(r.events, ", "))
	}
}

// WHAT THE LEDGER CANNOT SAY OR KEEP IS SAID AND TRIED AGAIN: a stop that cannot be read is not no
// stop, so nothing is looked for behind it, and a read whose outcome was not recorded is made again.
func TestALedgerThatRefusesIsTriedAgain(t *testing.T) {
	r := newMissedRig(t)
	r.stopErr, r.passes = errors.New("ledger"), 2

	r.m.run(t.Context())

	if len(r.events) != 0 || !slices.Equal(r.waits, []time.Duration{idleEvery, idleEvery}) ||
		!strings.Contains(r.log.String(), "could not read whether an idle stop is recorded") {
		t.Errorf("did %v after %v and said %s", r.events, r.waits, r.log.String())
	}

	r = newMissedRig(t)
	r.servedErr, r.readErr, r.passes = errors.New("ledger"), errors.New("ledger"), 3

	r.m.run(t.Context())

	pass := []string{"served", "receive", "queue read true"}
	want := append([]string{"late up to 5m0s before by 5m0s"}, slices.Repeat(pass, 3)...)

	if s := r.log.String(); !slices.Equal(r.events, want) || !strings.Contains(s, "could not record that keep-alives") ||
		!strings.Contains(s, "could not record how the read") {
		t.Errorf("did %s and said %s", strings.Join(r.events, ", "), s)
	}
}

// A WAKE WITH NO GROUP IS WRITTEN IN SCHEDULER'S DEFAULT ONE, so one found there is this
// deployment's; and one with no dead-letter queue reads none and records no read of one.
func TestWhatIsLookedForFollowsTheConfiguration(t *testing.T) {
	r := newMissedRig(t)
	wake := &config.IdleStopWakeConfig{Prefix: "dev-wake", Role: "arn:aws:iam::123456789012:role/wake"}
	cfg := &config.Config{Server: &config.ServerConfig{IdleStop: &config.IdleStopConfig{Wake: wake},
		Browsers: &config.BrowsersConfig{}}}

	m, err := newIdleMissed(cfg, r, r.now, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("newIdleMissed: %v", err)
	}

	if name, ok := m.wakeOf(wakesARN + "default/" + aWake); !ok || name != aWake {
		t.Errorf("a wake in the default group is read as %q, %t", name, ok)
	}

	if _, ok := m.wakeOf(wakesARN + "dev/" + aWake); ok {
		t.Error("a wake in another group is this deployment's")
	}

	if m.queue != nil || m.keepAlives || !m.readQueue(t.Context()) || len(r.events) != 0 {
		t.Errorf("with no queue, did %v", r.events)
	}

	wake.DeadLetter = "dev-wake-dlq"
	if _, err := newIdleMissed(cfg, r, r.now, slog.New(slog.DiscardHandler)); !errors.Is(err, awssqs.ErrInvalidQueue) {
		t.Errorf("a queue that is no ARN answered %v", err)
	}
}

// LATE SLOTS ARE COUNTED BEFORE THE CONTROL PLANE SAYS IT SERVES THEM, tried again until they are,
// and the queue is read at the start and then hourly, or at the next pass after a read that failed.
func TestWhatWasMissedIsLookedForAtEveryStart(t *testing.T) {
	r := newMissedRig(t)
	r.lateErr, r.late = errors.New("ledger"), alloc.IdleMissed{Missed: 2, DueAt: r.now.Add(-time.Hour)}
	r.passes, r.stopping = 15, 1

	r.m.run(t.Context())

	// THE STOP AN EARLIER PROCESS LEFT is settled first, looked at again as often as it is judged.
	if r.waits[0] != idleEvery || r.waits[1] != idleServedEvery {
		t.Errorf("waited %v", r.waits)
	}

	// READ TWICE AT A START, since a message an earlier process received is hidden from the first.
	want := []string{"late up to 5m0s before by 5m0s", "receive", "queue read true", "late up to 5m0s before by 5m0s",
		"served", "receive", "queue read true"}
	want = append(want, slices.Repeat([]string{"served"}, 11)...)
	want = append(want, "served", "receive", "queue read true")

	if !slices.Equal(r.events, want) {
		t.Errorf("did\n%s\nwant\n%s", strings.Join(r.events, "\n"), strings.Join(want, "\n"))
	}

	if !strings.Contains(r.notice["oncall"], "2 browser keep-alive slot(s)") {
		t.Errorf("owed %v", r.notice)
	}

	r = newMissedRig(t)
	r.m.keepAlives, r.receiveErr, r.passes = false, errors.New("AccessDenied"), 2

	r.m.run(t.Context())

	if want := []string{"receive", "queue read false", "receive", "queue read false"}; !slices.Equal(r.events, want) {
		t.Errorf("with no keep-alives and a queue that refuses, did %s", strings.Join(r.events, ", "))
	}

	// AND TWICE AFTER A READ THAT FAILED, which may have hidden what it received.
	r = newMissedRig(t)
	r.m.keepAlives, r.receiveErr, r.passes = false, errors.New("AccessDenied"), 5
	sleep := r.m.sleep
	r.m.sleep = func(ctx context.Context, d time.Duration) error {
		r.receiveErr = nil

		return sleep(ctx, d)
	}

	r.m.run(t.Context())

	if want := []string{"receive", "queue read false", "receive", "queue read true", "receive",
		"queue read true"}; !slices.Equal(r.events, want) {
		t.Errorf("after a read that failed, did %s", strings.Join(r.events, ", "))
	}
}

// THE CONTROLLER RUNS IT, with a beginning taken before its keep-alives' first pass. Its loop is reached only
// on a real EC2 host's configuration, so the order is read from the source.
func TestTheControllerLooksForWhatWasMissed(t *testing.T) {
	src, err := os.ReadFile("controlplane.go")
	if err != nil {
		t.Fatal(err)
	}

	last := -1

	for _, line := range []string{"began := time.Now()\n", `c.loops.Background("browser sessions", browsers.Run)`,
		"missed, err := newIdleMissed(cp.cfg, cp.allocator, began, stopper.log)", `c.loops.Background("missed wakes", missed.run)`} {
		at := bytes.Index(src, []byte(line))
		if at <= last || bytes.Count(src, []byte(line)) != 1 {
			t.Fatalf("the controller does not say %q once, after what comes before it", line)
		}

		last = at
	}
}
