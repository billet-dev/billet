package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/awsinstance"
	"github.com/billet-dev/billet/internal/awsscheduler"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/idlestop"
	"github.com/billet-dev/billet/internal/nodeplane"
)

// stopRig is a controller's idle stop over fakes that keep what it did in order: the
// exclusion, its record and cordon, the wake, the stop.
type stopRig struct {
	t      *testing.T
	now    time.Time
	idle   *fakeIdleLedger
	plane  fakePlane
	edge   *mutableActivity
	record *alloc.IdleStop
	events []string
	log    bytes.Buffer

	// What the fakes answer.
	held        bool
	beginErr    error
	createErr   error
	getErr      error
	getOther    bool
	stopErrs    []error
	deleteErr   error
	boot        string
	claimReport bool
	// onSleep runs after each sleep, with the duration slept, before it returns.
	onSleep func(d time.Duration)
	// shutdownOnLand ends the stop's wait for the host to stop, as its shutdown would.
	shutdownOnLand bool

	written  []awsscheduler.Wake
	schedule *awsscheduler.Wake
	// createdAt is the rig's clock when the wake was first written.
	createdAt time.Time

	s *idleStopper
}

// mutableActivity is an edge whose activity a test changes.
type mutableActivity struct {
	n    int
	last time.Time
}

func (m *mutableActivity) Activity() (int, time.Time) { return m.n, m.last }

func newStopRig(t *testing.T) *stopRig {
	t.Helper()

	r := &stopRig{
		t: t, now: idleNow, idle: quietLedger(`{"state":"none"}`, true),
		plane: fakePlane{"host": inContact(3)}, edge: &mutableActivity{last: idleNow.Add(-15 * time.Minute)},
		boot: "boot-1", claimReport: true, shutdownOnLand: true,
	}

	ref := &edgeActivityRef{}
	ref.store(r.edge, make(chan struct{}))

	judge := &idleJudge{
		keepAlives: true, ledger: r.idle, plane: r.plane, edge: ref, after: 15 * time.Minute,
		now: func() time.Time { return r.now }, started: idleNow.Add(-15 * time.Minute),
		log: slog.New(slog.NewTextHandler(&r.log, nil)),
	}

	r.s = &idleStopper{
		judge: judge, ledger: r, wake: r, ec2: r,
		cfg: config.IdleStopWakeConfig{
			Role: "arn:aws:iam::123456789012:role/wake", Group: "billet", Prefix: "dev-wake",
			DeadLetter: "arn:aws:sqs:us-west-2:123456789012:wake-dlq",
		},
		exclusion: func(context.Context) (func() error, error) {
			if r.held {
				return nil, errors.New("held by another command")
			}

			r.events = append(r.events, "exclusion")

			return func() error { r.events = append(r.events, "release"); return nil }, nil
		},
		instance: func(context.Context) (string, error) { return "i-0123456789abcdef0", nil },
		bootID:   func() (string, error) { return r.boot, nil },
		sleep:    r.sleep,
		log:      judge.log,
	}

	return r
}

func (r *stopRig) sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	r.now = r.now.Add(d)

	// THE NODE REPORTS ITS CLAIM, as it does every 30 s, once the stop waits for it.
	if r.claimReport {
		c := r.plane["host"]
		c.ClaimAt = r.now
		r.plane["host"] = c
	}

	if r.onSleep != nil {
		r.onSleep(d)
	}

	if d == idleLandWithin && r.shutdownOnLand {
		return context.Canceled
	}

	return nil
}

// The fake ledger of the stop's record: one at a time, its cordon in the judge's ledger.

func (r *stopRig) BeginIdleStop(_ context.Context, plan alloc.IdleStopPlan) (alloc.IdleStop, error) {
	if r.beginErr != nil {
		return alloc.IdleStop{}, r.beginErr
	}

	if r.record != nil {
		return alloc.IdleStop{}, alloc.ErrIdleStopUnderWay
	}

	at := r.now.Format(time.RFC3339Nano)
	st := alloc.IdleStop{
		Phase: alloc.IdleStopCordoned, Node: plan.Node, CordonedAt: at, Schedule: plan.Schedule,
		WakeAt: plan.WakeAt, Instance: plan.Instance, BootID: plan.BootID, Epoch: 1, BeganAt: at,
	}
	r.record = &st
	r.idle.l.Cordons = append(r.idle.l.Cordons, alloc.IdleCordon{Node: plan.Node, CordonedAt: at})
	r.events = append(r.events, "begin")

	return st, nil
}

func (r *stopRig) AdvanceIdleStop(_ context.Context, s alloc.IdleStop, to string) (alloc.IdleStop, error) {
	if r.record == nil || r.record.BeganAt != s.BeganAt || r.record.Phase != s.Phase {
		return s, alloc.ErrIdleStopGone
	}

	r.record.Phase = to
	s.Phase = to
	r.events = append(r.events, "advance "+to)

	return s, nil
}

func (r *stopRig) EndIdleStop(_ context.Context, s alloc.IdleStop) (bool, error) {
	if r.record == nil || r.record.BeganAt != s.BeganAt {
		return false, alloc.ErrIdleStopGone
	}

	r.record = nil

	lifted := false
	r.idle.l.Cordons = slices.DeleteFunc(r.idle.l.Cordons, func(c alloc.IdleCordon) bool {
		own := c.Node == s.Node && c.CordonedAt == s.CordonedAt
		lifted = lifted || own

		return own
	})
	r.events = append(r.events, "end")

	return lifted, nil
}

func (r *stopRig) RecordedIdleStop(context.Context) (alloc.IdleStop, bool, error) {
	if r.record == nil {
		return alloc.IdleStop{}, false, nil
	}

	return *r.record, true, nil
}

// The fake Scheduler: one schedule, read back as written unless told otherwise.

func (r *stopRig) Create(_ context.Context, w awsscheduler.Wake) (string, error) {
	r.events = append(r.events, "create")
	r.written = append(r.written, w)

	if r.createdAt.IsZero() {
		r.createdAt = r.now
	}

	if r.createErr == nil || errors.Is(r.createErr, errWroteButAnswered) {
		r.schedule = &w
	}

	if errors.Is(r.createErr, errWroteButAnswered) {
		return "", errors.New("awsscheduler: an answer that never came")
	}

	return "arn:aws:scheduler:us-west-2:123456789012:schedule/" + w.Group + "/" + w.Name, r.createErr
}

// errWroteButAnswered is a create Scheduler carried out whose answer was lost.
var errWroteButAnswered = errors.New("wrote, answer lost")

func (r *stopRig) Get(_ context.Context, name, group string) (awsscheduler.Schedule, error) {
	r.events = append(r.events, "get")

	if r.getErr != nil {
		return awsscheduler.Schedule{}, r.getErr
	}

	if r.schedule == nil || r.schedule.Name != name {
		return awsscheduler.Schedule{}, awsscheduler.ErrNotFound
	}

	w := *r.schedule
	if r.getOther {
		w.At = w.At.Add(time.Hour)
	}

	return scheduleAsWritten(w), nil
}

func (r *stopRig) Delete(_ context.Context, name, _ string) error {
	r.events = append(r.events, "delete")

	if r.deleteErr != nil {
		return r.deleteErr
	}

	if r.schedule == nil || r.schedule.Name != name {
		return awsscheduler.ErrNotFound
	}

	r.schedule = nil

	return nil
}

// The fake EC2: each ask answers the next of stopErrs, then acceptance.

func (r *stopRig) Stop(_ context.Context, instance string) (string, error) {
	r.events = append(r.events, "stop "+instance)

	if len(r.stopErrs) > 0 {
		err := r.stopErrs[0]
		r.stopErrs = r.stopErrs[1:]

		return "", err
	}

	return "stopping", nil
}

// scheduleAsWritten is the schedule Scheduler answers for w, which Is holds to w.
func scheduleAsWritten(w awsscheduler.Wake) awsscheduler.Schedule {
	return awsscheduler.ScheduleOf(w)
}

// verdict is the judge's verdict over the rig, which a test asserts says stop.
func (r *stopRig) verdict() idlestop.Verdict {
	r.t.Helper()

	v := r.s.judge.judge(r.t.Context())
	if !v.Stop {
		r.t.Fatalf("the rig's deployment is not idle: %+v", v)
	}

	return v
}

func (r *stopRig) said() string { return strings.Join(r.events, ", ") }

// A STOP CARRIED THROUGH (#2256 part B2): the exclusion, the record with its cordon, a claim
// received after the cordon, the wake written and read back, each phase recorded before the
// next step, EC2 asked last, and the exclusion released; the wake is the verdict's, at this
// instance, by the configured role, group and prefix, and the record stays for the next start.
func TestAStopIsCarriedThroughInItsOrder(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	v := r.verdict()
	r.s.once(t.Context())

	want := "exclusion, begin, create, get, advance wake_written, advance stop_asked, stop i-0123456789abcdef0, release"
	if got := r.said(); got != want {
		t.Fatalf("the stop did\n  %s\nwant\n  %s\n%s", got, want, r.log.String())
	}

	if len(r.written) != 1 {
		t.Fatalf("wakes written: %d", len(r.written))
	}

	// ONLY ONCE A CLAIM ARRIVED PAST THE MARGIN: the rig's node reports at each of the stop's
	// waits, the first of them inside the margin.
	if !r.createdAt.After(idleNow.Add(idleClaimMargin)) {
		t.Errorf("the wake was written at %s, within %s of the cordon at %s", r.createdAt, idleClaimMargin, idleNow)
	}

	w := r.written[0]
	if !w.At.Equal(v.Wake) || w.Instance != "i-0123456789abcdef0" || w.RoleARN != r.s.cfg.Role ||
		w.Group != "billet" || w.DeadLetterARN != r.s.cfg.DeadLetter || !strings.HasPrefix(w.Name, "dev-wake-") ||
		len(w.Name) != len("dev-wake")+config.IdleWakeSuffixLen || w.Retries != awsscheduler.MaxRetries ||
		w.MaxAge != idleWakeAge {
		t.Errorf("the wake written is %+v, want the verdict's wake %s for this instance", w, v.Wake)
	}

	if r.record == nil || r.record.Phase != alloc.IdleStopStopAsked || r.record.Schedule != w.Name ||
		r.record.BootID != "boot-1" || r.schedule == nil || len(r.idle.l.Cordons) != 1 {
		t.Errorf("after the stop the record is %+v, the wake %v and the cordons %v; want all kept for the next start",
			r.record, r.schedule, r.idle.l.Cordons)
	}
}

// A STOP THAT CANNOT GO ON IS UNDONE WHOLE before EC2 is asked: its cordon lifted, its record
// forgotten, its wake deleted where one may have been written, never EC2 asked.
func TestAStopThatCannotGoOnIsUndoneWhole(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		change func(r *stopRig)
		want   string
	}{
		"no claim reported after the cordon": {func(r *stopRig) { r.claimReport = false },
			"exclusion, begin, end, release"},
		"a request while it waits for the claim": {func(r *stopRig) {
			r.onSleep = func(time.Duration) { r.edge.last = r.now }
		}, "exclusion, begin, end, release"},
		"a request in flight while it waits": {func(r *stopRig) {
			r.onSleep = func(time.Duration) { r.edge.n = 1 }
		}, "exclusion, begin, end, release"},
		"a session on the second look": {func(r *stopRig) {
			r.onSleep = func(time.Duration) { r.idle.l.OpenSessions = 1 }
		}, "exclusion, begin, end, release"},
		"an operator's cordon on the second look": {func(r *stopRig) {
			r.onSleep = func(time.Duration) {
				if !slices.ContainsFunc(r.idle.l.Cordons, func(c alloc.IdleCordon) bool { return c.CordonedAt == "earlier" }) {
					r.idle.l.Cordons = append(r.idle.l.Cordons, alloc.IdleCordon{Node: "host", CordonedAt: "earlier"})
				}
			}
		}, "exclusion, begin, end, release"},
		"work due before its wake on the second look": {func(r *stopRig) {
			r.onSleep = func(time.Duration) { r.idle.l.NextWebhook = r.now.Add(30 * time.Minute) }
		}, "exclusion, begin, end, release"},
		"a wake not read back": {func(r *stopRig) { r.getErr = awsscheduler.ErrNotFound },
			"exclusion, begin, create, get, delete, end, release"},
		"a wake read back as another": {func(r *stopRig) { r.getOther = true },
			"exclusion, begin, create, get, delete, end, release"},
		"a request once the wake is written": {func(r *stopRig) {
			r.onSleep = nil
			r.createErr = nil
			r.s.wake = &wakeThen{stopRig: r, then: func() { r.edge.last = r.now.Add(time.Second) }}
		}, "exclusion, begin, create, get, advance wake_written, delete, end, release"},
		"a request as the stop is recorded asked": {func(r *stopRig) {
			r.s.ledger = &askThen{stopRig: r, then: func() { r.edge.last = r.now.Add(time.Second) }}
		}, "exclusion, begin, create, get, advance wake_written, advance stop_asked, delete, end, release"},
		"EC2's refusal": {func(r *stopRig) {
			r.stopErrs = []error{&awsinstance.APIError{Status: 403, Code: "UnauthorizedOperation"}}
		}, "exclusion, begin, create, get, advance wake_written, advance stop_asked, stop i-0123456789abcdef0, " +
			"delete, end, release"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newStopRig(t)
			r.verdict()
			c.change(r)
			r.s.once(t.Context())

			if got := r.said(); got != c.want {
				t.Fatalf("the stop did\n  %s\nwant\n  %s\n%s", got, c.want, r.log.String())
			}

			if r.record != nil || r.schedule != nil || len(r.idle.l.Cordons) > 1 ||
				(len(r.idle.l.Cordons) == 1 && r.idle.l.Cordons[0].CordonedAt != "earlier") {
				t.Errorf("after the undo the record is %+v, the wake %v and the cordons %v; want only an "+
					"operator's cordon left", r.record, r.schedule, r.idle.l.Cordons)
			}

			if !strings.Contains(r.log.String(), "the idle stop is undone") {
				t.Errorf("the undo was not said:\n%s", r.log.String())
			}
		})
	}
}

// askThen is the rig's ledger, running then once the stop is recorded asked.
type askThen struct {
	*stopRig
	then func()
}

func (a *askThen) AdvanceIdleStop(ctx context.Context, s alloc.IdleStop, to string) (alloc.IdleStop, error) {
	st, err := a.stopRig.AdvanceIdleStop(ctx, s, to)
	if err == nil && to == alloc.IdleStopStopAsked {
		a.then()
	}

	return st, err
}

// wakeThen is the rig's Scheduler, running then once a wake is read back.
type wakeThen struct {
	*stopRig
	then func()
}

func (w *wakeThen) Get(ctx context.Context, name, group string) (awsscheduler.Schedule, error) {
	s, err := w.stopRig.Get(ctx, name, group)
	if err == nil {
		w.then()
	}

	return s, err
}

// A WAKE WHOSE CREATE WAS ANSWERED BADLY IS THE READ'S TO JUDGE: one Scheduler holds as written
// goes on, and the stop with it.
func TestAWakeWhoseCreateAnswerWasLostIsReadBack(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	r.verdict()
	r.createErr = errWroteButAnswered
	r.s.once(t.Context())

	if !strings.Contains(r.said(), "stop i-0123456789abcdef0") || r.record == nil {
		t.Fatalf("a wake read back as written after a lost answer did not go on: %s\n%s", r.said(), r.log.String())
	}
}

// ONCE EC2 MAY HAVE TAKEN THE STOP, ITS WAKE IS NEVER DELETED: answers it cannot read are asked
// again, and a host that still runs past the bound, whether EC2 accepted or never answered,
// lifts its cordon and keeps its wake, which starts a running host to no effect.
func TestAStopEC2MayHaveTakenKeepsItsWake(t *testing.T) {
	t.Parallel()

	unknown := errors.New("awsinstance: the connection ended")

	for name, errs := range map[string][]error{
		"accepted":                          nil,
		"accepted on a second ask":          {unknown},
		"never answered":                    {unknown, unknown, unknown},
		"throttled, then never answer":      {&awsinstance.APIError{Status: 400, Code: "RequestLimitExceeded"}, unknown, unknown},
		"in a state it would not stop from": {&awsinstance.APIError{Status: 400, Code: "IncorrectInstanceState"}, unknown, unknown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newStopRig(t)
			r.verdict()
			r.stopErrs = errs
			r.shutdownOnLand = false
			r.s.once(t.Context())

			asks := min(len(errs)+1, idleStopAsks)
			if got := strings.Count(r.said(), "stop i-"); got != asks {
				t.Errorf("EC2 was asked %d times, want %d: %s", got, asks, r.said())
			}

			if strings.Contains(r.said(), "delete") || r.schedule == nil {
				t.Fatalf("a stop EC2 may have taken lost its wake: %s", r.said())
			}

			if !strings.HasSuffix(r.said(), "end, release") || r.record != nil || len(r.idle.l.Cordons) != 0 {
				t.Errorf("a host still running past the bound kept its cordon or record: %s, %+v", r.said(), r.record)
			}
		})
	}
}

// A STOP THE EXCLUSION OR THE LEDGER REFUSES DOES NOTHING: no cordon, no wake, no stop.
func TestAStopRefusedBeforeItsRecordDoesNothing(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(r *stopRig){
		"the authority held":    func(r *stopRig) { r.held = true },
		"its node cordoned":     func(r *stopRig) { r.beginErr = alloc.ErrIdleStopRefused },
		"another stop recorded": func(r *stopRig) { r.beginErr = alloc.ErrIdleStopUnderWay },
	} {
		r := newStopRig(t)
		r.verdict()
		change(r)
		r.s.once(t.Context())

		if strings.Contains(r.said(), "create") || strings.Contains(r.said(), "stop i-") || r.record != nil {
			t.Errorf("a stop with %s did %s", name, r.said())
		}
	}
}

// AN EARLIER STOP IS SETTLED AT A START, BY WHAT IT DID (#2256 part B2): on another boot its host
// stopped and was started again, so its wake is deleted and its cordon lifted; on this boot one
// that never asked EC2 is undone whole; one EC2 was asked for holds its cordon while it may land,
// then lifts it and keeps its wake; and one the start cannot read, or a boot it cannot read,
// holds everything. Nothing is judged, and nothing stopped, while one is recorded.
func TestAnEarlierStopIsSettledByWhatItDid(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		phase, boot string
		upFor       time.Duration
		want        string
		kept        bool
	}{
		"stopped and started again": {alloc.IdleStopStopAsked, "boot-2", time.Minute, "delete, end", false},
		"cordoned on this boot":     {alloc.IdleStopCordoned, "boot-1", time.Minute, "delete, end", false},
		"wake written on this boot": {alloc.IdleStopWakeWritten, "boot-1", time.Minute, "delete, end", false},
		"asked, may land yet":       {alloc.IdleStopStopAsked, "boot-1", time.Minute, "", true},
		"asked, did not land":       {alloc.IdleStopStopAsked, "boot-1", idleLandWithin, "end", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newStopRig(t)
			r.boot = c.boot
			r.s.judge.started = r.now.Add(-c.upFor)
			wake := awsscheduler.Wake{Name: "dev-wake-1", Group: "billet"}
			r.schedule = &wake
			r.record = &alloc.IdleStop{
				Phase: c.phase, Node: "host", CordonedAt: "cordon", Schedule: "dev-wake-1",
				WakeAt: r.now.Add(time.Hour), Instance: "i-0123456789abcdef0", BootID: "boot-1", BeganAt: "cordon",
			}
			r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "cordon"}}

			r.s.once(t.Context())

			if got := r.said(); got != c.want {
				t.Fatalf("settling did %q, want %q\n%s", got, c.want, r.log.String())
			}

			if (r.record != nil) != c.kept || (len(r.idle.l.Cordons) == 1) != c.kept {
				t.Errorf("the record %+v and cordons %v after settling; kept %t", r.record, r.idle.l.Cordons, c.kept)
			}

			if deleted := strings.Contains(c.want, "delete"); (r.schedule == nil) != deleted {
				t.Errorf("the wake after settling is %v; deleted %t", r.schedule, deleted)
			}
		})
	}

	for name, change := range map[string]func(r *stopRig){
		"an unreadable record": func(r *stopRig) { r.s.ledger = unreadableStops{r} },
		"an unreadable boot": func(r *stopRig) {
			r.s.bootID = func() (string, error) { return "", errors.New("no /proc") }
		},
	} {
		r := newStopRig(t)
		r.record = &alloc.IdleStop{Phase: alloc.IdleStopCordoned, Node: "host", CordonedAt: "c", BeganAt: "c",
			BootID: "boot-0", Schedule: "dev-wake-1"}
		change(r)
		r.s.once(t.Context())

		if r.said() != "" || r.record == nil {
			t.Errorf("%s did %q and left the record %+v; want everything held", name, r.said(), r.record)
		}
	}
}

// unreadableStops is a ledger whose record cannot be read.
type unreadableStops struct{ *stopRig }

func (unreadableStops) RecordedIdleStop(context.Context) (alloc.IdleStop, bool, error) {
	return alloc.IdleStop{}, false, fmt.Errorf("%w: a wake of no time", alloc.ErrIdleUnreadable)
}

// THE STOP'S OWN CORDON ALONE IS SET ASIDE: the judge, given the stop, reads no operator in it,
// and reads one in a cordon of another time or another host.
func TestOnlyTheStopsOwnCordonIsSetAside(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	own := alloc.IdleStop{Node: "host", CordonedAt: "mine"}

	for name, c := range map[string]struct {
		cordons  []alloc.IdleCordon
		operator bool
	}{
		"its own":                {[]alloc.IdleCordon{{Node: "host", CordonedAt: "mine"}}, false},
		"another time":           {[]alloc.IdleCordon{{Node: "host", CordonedAt: "theirs"}}, true},
		"another host":           {[]alloc.IdleCordon{{Node: "other", CordonedAt: "mine"}}, true},
		"its own and an another": {[]alloc.IdleCordon{{Node: "host", CordonedAt: "mine"}, {Node: "x", CordonedAt: "y"}}, true},
	} {
		r.idle.l.Cordons = c.cordons
		if f := r.s.judge.facts(t.Context(), &own); f.Operator != c.operator {
			t.Errorf("%s: operator %t, want %t", name, f.Operator, c.operator)
		}

		if f := r.s.judge.facts(t.Context(), nil); !f.Operator {
			t.Errorf("%s with no stop under way reads no operator", name)
		}
	}
}

var _ nodeplane.Contact
