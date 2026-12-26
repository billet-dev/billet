package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/idlestop"
	"github.com/billet-dev/billet/internal/nodeplane"
)

type fakeIdleLedger struct {
	l     alloc.IdleLedger
	err   error
	reads int
	// room, owed and heldErr are its word on the keep-alive window, asked of the bounds heldOf.
	room, owed time.Time
	heldErr    error
	heldOf     []string
	// onHold is what happens as the window is read.
	onHold func()
}

func (f *fakeIdleLedger) KeepAliveHold(_ context.Context, window time.Duration, limit int) (time.Time, time.Time, error) {
	f.heldOf = append(f.heldOf, fmt.Sprintf("%d in %s", limit, window))
	if f.onHold != nil {
		f.onHold()
	}

	return f.room, f.owed, f.heldErr
}

func (f *fakeIdleLedger) IdleLedger(context.Context) (alloc.IdleLedger, error) {
	f.reads++

	return f.l, f.err
}

type fakeActivity struct {
	n    int
	last time.Time
}

func (f fakeActivity) Activity() (int, time.Time) { return f.n, f.last }

// fakePlane holds the nodes it is given, each as its contact says.
type fakePlane map[string]nodeplane.Contact

// AskClaim keeps the question beside the node, for a rig's node to answer.
func (f fakePlane) AskClaim(name, stop string, epoch int64) (string, bool) {
	c, held := f[name]
	if !held || c.Epoch != epoch || (c.ClaimStop == stop && c.ClaimRefused) {
		return "", false
	}

	if c.ClaimStop != stop {
		c.ClaimRefused = false
	}

	asked := f[name+askedOf]
	asked.Epoch++
	asked.ClaimAnswered = fmt.Sprintf("question-%d", asked.Epoch)
	f[name+askedOf] = asked

	c.ClaimStop, c.ClaimAnswered = stop, ""
	f[name] = c

	return asked.ClaimAnswered, true
}

// askedOf names, beside a node, the entry its newest question is kept in.
const askedOf = " asked"

func (f fakePlane) ContactOf(name string) (nodeplane.Contact, bool) {
	c, ok := f[name]

	return c, ok
}

// inContact is a node the plane holds at epoch, heard from lately, running nothing.
func inContact(epoch int64) nodeplane.Contact {
	return nodeplane.Contact{Epoch: epoch, InContact: true, RunsNothing: true, Alone: true, Asked: true}
}

var idleNow = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

// idleJudgeOver is a judge over ledger and an edge that served last a window ago, started a
// window ago, logging to log.
func idleJudgeOver(ledger *fakeIdleLedger, log *bytes.Buffer) *idleJudge {
	edge := &edgeActivityRef{}
	edge.store(fakeActivity{last: idleNow.Add(-15 * time.Minute)}, make(chan struct{}))

	return &idleJudge{keepAlives: true, ledger: ledger, plane: fakePlane{"host": inContact(3)}, edge: edge, after: 15 * time.Minute,
		now:     func() time.Time { return idleNow },
		started: idleNow.Add(-15 * time.Minute), log: slog.New(slog.NewTextHandler(log, nil))}
}

func quietLedger(claim string, current bool) *fakeIdleLedger {
	return &fakeIdleLedger{l: alloc.IdleLedger{Nodes: []alloc.IdleNode{{Name: "host", Live: true, Claim: claim,
		Current: current, Epoch: 3, Provider: string(config.ProviderLambdaMicroVM), Inventory: true,
		InventoryAt: idleNow.Add(-time.Minute)}},
		AdmissionOpen: true}}
}

// THE ONE NODE IS THIS HOST'S ONLY AS THE LEDGER AND THE PLANE BOTH HOLD IT, at one registration,
// and only as a lambda-microvm node (#2256): a node the plane has forgotten, holds at another
// registration, or of another provider keeps the host up.
func TestTheOneNodeIsThisHostsOnlyAsLedgerAndPlaneHoldIt(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer

	for name, change := range map[string]func(*idleJudge, *fakeIdleLedger){
		"forgotten by the plane":       func(j *idleJudge, _ *fakeIdleLedger) { j.plane = fakePlane{} },
		"at another registration":      func(j *idleJudge, _ *fakeIdleLedger) { j.plane = fakePlane{"host": inContact(4)} },
		"of another provider":          func(_ *idleJudge, l *fakeIdleLedger) { l.l.Nodes[0].Provider = "firecracker" },
		"out of contact by the ledger": func(_ *idleJudge, l *fakeIdleLedger) { l.l.Nodes[0].Live = false },
		"out of contact by the plane": func(j *idleJudge, _ *fakeIdleLedger) {
			j.plane = fakePlane{"host": nodeplane.Contact{Epoch: 3, RunsNothing: true, Alone: true}}
		},
		"with no inventory reported": func(_ *idleJudge, l *fakeIdleLedger) { l.l.Nodes[0].Inventory = false },
		"running an instance":        func(_ *idleJudge, l *fakeIdleLedger) { l.l.Nodes[0].Running = 1 },
		"running by the plane's word": func(j *idleJudge, _ *fakeIdleLedger) {
			j.plane = fakePlane{"host": nodeplane.Contact{Epoch: 3, InContact: true, Alone: true}}
		},
		"beside another the plane holds": func(j *idleJudge, _ *fakeIdleLedger) {
			j.plane = fakePlane{"host": nodeplane.Contact{Epoch: 3, InContact: true, RunsNothing: true}}
		},
	} {
		ledger := quietLedger(`{"state":"none"}`, true)
		j := idleJudgeOver(ledger, &log)
		change(j, ledger)

		if v := j.judge(t.Context()); v.Stop || len(v.Reasons) != 1 || v.Reasons[0] != idlestop.ReasonNode {
			t.Errorf("a node %s: %+v, want the host up for its node alone", name, v)
		}
	}
}

// AN OPERATOR AT WORK, A RUNNER LEASE AND AN UNSETTLED GOLDEN REACH THE JUDGE.
func TestAnOperatorALeaseAndAGoldenReachTheJudge(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer

	for name, tc := range map[string]struct {
		change func(*alloc.IdleLedger)
		want   idlestop.Reason
	}{
		"a barrier":        {func(l *alloc.IdleLedger) { l.BarrierOpen = true }, idlestop.ReasonOperator},
		"admission sealed": {func(l *alloc.IdleLedger) { l.AdmissionOpen = false }, idlestop.ReasonOperator},
		"a cordon": {func(l *alloc.IdleLedger) {
			l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "2026-12-19T00:00:00Z"}}
		}, idlestop.ReasonOperator},
		"a lease":   {func(l *alloc.IdleLedger) { l.OpenLeases = 1 }, idlestop.ReasonLease},
		"a golden":  {func(l *alloc.IdleLedger) { l.Unsettled = 1 }, idlestop.ReasonGolden},
		"a compute": {func(l *alloc.IdleLedger) { l.OpenComputes = 1 }, idlestop.ReasonCompute},
		"a rollout": {func(l *alloc.IdleLedger) { l.RolloutOpen = true }, idlestop.ReasonRollout},
	} {
		ledger := quietLedger(`{"state":"none"}`, true)
		tc.change(&ledger.l)

		if v := idleJudgeOver(ledger, &log).judge(t.Context()); v.Stop || len(v.Reasons) != 1 || v.Reasons[0] != tc.want {
			t.Errorf("%s: %+v, want the host up for %s alone", name, v, tc.want)
		}
	}
}

// THE CLOCK IS READ AFTER THE LEDGER: a ledger read that takes seconds leaves the verdict counted
// from when it ended, never from before it began, and one past idleObserveWithin is unread.
func TestTheClockIsReadAfterTheLedger(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer

	clock := idleNow
	slow := &slowLedger{l: quietLedger(`{"state":"none"}`, true).l, during: func() { clock = clock.Add(10 * time.Second) }}
	j := idleJudgeOver(&fakeIdleLedger{}, &log)
	j.ledger, j.now = slow, func() time.Time { return clock }

	if v := j.judge(t.Context()); !v.Stop || !v.Wake.Equal(idleNow.Add(10*time.Second).Add(idlestop.MaxSleep)) {
		t.Errorf("after a 10s ledger read: %+v, want a stop woken %s after the read ended", v, idlestop.MaxSleep)
	}

	// A READ PAST THE BOUND IS UNREAD.
	clock = idleNow
	slow.during = func() { clock = clock.Add(idleObserveWithin + time.Second) }

	if v := j.judge(t.Context()); v.Stop || v.Reasons[0] != idlestop.ReasonUnread {
		t.Errorf("after a read past the bound: %+v, want the host up, unread", v)
	}
}

// slowLedger answers l, running during first, as a read that took that long.
type slowLedger struct {
	l      alloc.IdleLedger
	during func()
}

func (s *slowLedger) KeepAliveHold(context.Context, time.Duration, int) (time.Time, time.Time, error) {
	return time.Time{}, time.Time{}, nil
}

func (s *slowLedger) IdleLedger(context.Context) (alloc.IdleLedger, error) {
	s.during()

	return s.l, nil
}

// A NODE'S CLAIM IS NONE ONLY AS ITS PRESENT REGISTRATION REPORTED IT (#2256): reported none
// under it, the host may stop; reported under an earlier one, never reported, held, or not a
// claim at all, it stays up for its node.
func TestANodesClaimIsNoneOnlyAsItsRegistrationReportedIt(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer

	if v := idleJudgeOver(quietLedger(`{"state":"none"}`, true), &log).judge(t.Context()); !v.Stop {
		t.Fatalf("a quiet deployment whose node reported no claim: %+v, want a stop", v)
	}

	for name, ledger := range map[string]*fakeIdleLedger{
		"an earlier registration's": quietLedger(`{"state":"none"}`, false),
		"never reported":            quietLedger("", true),
		"held":                      quietLedger(`{"state":"held","kind":"converge-guard"}`, true),
		"not a claim":               quietLedger(`{"state":`, true),
	} {
		v := idleJudgeOver(ledger, &log).judge(t.Context())
		if v.Stop || len(v.Reasons) != 1 || v.Reasons[0] != idlestop.ReasonNode {
			t.Errorf("a claim %s: %+v, want the host up for its node alone", name, v)
		}
	}
}

// WHAT COULD NOT BE READ KEEPS THE HOST UP: a ledger that failed, or an edge not yet served.
func TestWhatCouldNotBeReadKeepsTheHostUp(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer

	failed := idleJudgeOver(&fakeIdleLedger{err: errors.New("the disk is gone")}, &log)
	if v := failed.judge(t.Context()); v.Stop || v.Reasons[0] != idlestop.ReasonUnread {
		t.Errorf("a ledger that failed: %+v, want the host up, unread", v)
	}

	unserved := idleJudgeOver(quietLedger(`{"state":"none"}`, true), &log)
	unserved.edge = &edgeActivityRef{}

	if v := unserved.judge(t.Context()); v.Stop || v.Reasons[0] != idlestop.ReasonUnread {
		t.Errorf("an edge not served: %+v, want the host up, unread", v)
	}

	// AN EDGE THAT STOPPED SERVING IS NOT QUIET, IT IS GONE.
	stopped := idleJudgeOver(quietLedger(`{"state":"none"}`, true), &log)
	gone := make(chan struct{})
	stopped.edge.store(fakeActivity{last: idleNow.Add(-15 * time.Minute)}, gone)

	if v := stopped.judge(t.Context()); !v.Stop {
		t.Fatalf("an edge serving: %+v, want a stop", v)
	}

	close(gone)

	if v := stopped.judge(t.Context()); v.Stop || v.Reasons[0] != idlestop.ReasonUnread {
		t.Errorf("an edge that stopped serving: %+v, want the host up, unread", v)
	}

	// A NODE'S INVENTORY REACHES THE JUDGE WITH ITS TIME: one never stamped is none.
	unstamped := quietLedger(`{"state":"none"}`, true)
	unstamped.l.Nodes[0].InventoryAt = time.Time{}

	if v := idleJudgeOver(unstamped, &log).judge(t.Context()); v.Stop || v.Reasons[0] != idlestop.ReasonNode {
		t.Errorf("an inventory of no time: %+v, want the host up for its node", v)
	}
}

// THE LEDGER'S FACTS REACH THE JUDGE WHOLE: a session read there keeps the host up, and the
// due work read there is its wake.
func TestTheLedgersFactsReachTheJudgeWhole(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer

	busy := quietLedger(`{"state":"none"}`, true)
	busy.l.OpenSessions = 1

	if v := idleJudgeOver(busy, &log).judge(t.Context()); v.Stop || v.Reasons[0] != idlestop.ReasonSession {
		t.Errorf("a session in the ledger: %+v, want the host up for it", v)
	}

	// EACH KIND OF DUE WORK REACHES THE JUDGE ON ITS OWN.
	at := idleNow.Add(2 * time.Hour)

	for name, set := range map[string]func(*alloc.IdleLedger){
		"a keep-alive": func(l *alloc.IdleLedger) { l.NextKeepAlive = at },
		"a webhook":    func(l *alloc.IdleLedger) { l.NextWebhook = at },
		"an alert":     func(l *alloc.IdleLedger) { l.NextAlert = at },
	} {
		due := quietLedger(`{"state":"none"}`, true)
		set(&due.l)

		if v := idleJudgeOver(due, &log).judge(t.Context()); !v.Stop || !v.Due.Equal(at) ||
			!v.Wake.Equal(at.Add(-idlestop.StartupLead)) {
			t.Errorf("%s owed in two hours: %+v, want a stop due then, woken its lead before", name, v)
		}
	}
}

// THE VERDICT IS SAID WHEN IT CHANGES, and not again while it stands, though its daily cap on
// the wake moves with the clock every judgement.
func TestTheVerdictIsSaidWhenItChanges(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer

	ledger := quietLedger(`{"state":"none"}`, true)
	j := idleJudgeOver(ledger, &log)

	clock := idleNow
	j.now = func() time.Time {
		clock = clock.Add(time.Second)

		return clock
	}

	j.judge(t.Context())
	j.judge(t.Context())

	ledger.l.OpenSessions = 1
	j.judge(t.Context())
	j.judge(t.Context())

	ledger.l.OpenSessions = 0
	j.judge(t.Context())

	ledger.l.NextWebhook = idleNow.Add(3 * time.Hour)
	j.judge(t.Context())
	j.judge(t.Context())

	if got := strings.Count(log.String(), "may stop"); got != 3 {
		t.Errorf("an idle verdict, then idle again, then a new wake, was said %d times, want 3:\n%s", got,
			log.String())
	}

	if got := strings.Count(log.String(), "stays up"); got != 1 || !strings.Contains(log.String(), "session") {
		t.Errorf("a busy verdict was said %d times, want once naming its session:\n%s", got, log.String())
	}
}

// THE EDGE IS READ AFTER THE LEDGER: a request that begins while the ledger is read, as one
// that opens a session does after the ledger saw none, is seen in flight.
func TestTheEdgeIsReadAfterTheLedger(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer

	j := idleJudgeOver(&fakeIdleLedger{}, &log)
	j.ledger = &slowLedger{l: quietLedger(`{"state":"none"}`, true).l, during: func() {
		j.edge.store(fakeActivity{n: 1, last: idleNow.Add(-15 * time.Minute)}, make(chan struct{}))
	}}

	if v := j.judge(t.Context()); v.Stop || len(v.Reasons) != 1 || v.Reasons[0] != idlestop.ReasonRequest {
		t.Errorf("a request begun during the ledger's read: %+v, want the host up for it", v)
	}
}

// A REQUEST ENDED WITHIN THE WINDOW KEEPS THE HOST UP, nothing in flight: a window of an hour,
// a request ended half an hour ago.
func TestARequestEndedWithinTheWindowKeepsTheHostUp(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer

	j := idleJudgeOver(quietLedger(`{"state":"none"}`, true), &log)
	j.after, j.started = time.Hour, idleNow.Add(-2*time.Hour)
	j.edge.store(fakeActivity{last: idleNow.Add(-30 * time.Minute)}, make(chan struct{}))

	if v := j.judge(t.Context()); v.Stop || len(v.Reasons) != 1 || v.Reasons[0] != idlestop.ReasonRequest {
		t.Errorf("a request ended half an hour into an hour's window: %+v, want the host up for it", v)
	}

	j.edge.store(fakeActivity{last: idleNow.Add(-time.Hour)}, make(chan struct{}))

	if v := j.judge(t.Context()); !v.Stop {
		t.Errorf("a request ended an hour ago: %+v, want a stop", v)
	}
}

// A KEEP-ALIVE NOTHING FIRES IS NO DUE WORK: with keep-alives configured off, a slot left in the
// ledger, which no loop advances, neither holds the host up nor wakes it.
func TestAKeepAliveNothingFiresIsNoDueWork(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer

	ledger := quietLedger(`{"state":"none"}`, true)
	ledger.l.NextKeepAlive = idleNow.Add(time.Minute)

	on := idleJudgeOver(ledger, &log)
	if v := on.judge(t.Context()); v.Stop || v.Reasons[0] != idlestop.ReasonDueSoon {
		t.Fatalf("a keep-alive due in a minute, keep-alives on: %+v, want the host up, due soon", v)
	}

	off := idleJudgeOver(ledger, &log)
	off.keepAlives = false

	if v := off.judge(t.Context()); !v.Stop || !v.Due.IsZero() {
		t.Errorf("the same slot with keep-alives off: %+v, want a stop with nothing due", v)
	}
}

// A SLOT THE DEPLOYMENT'S CAP HOLDS IS OWED ONCE THE CAP HAS ROOM (#2535), or when another comes due
// sooner, so it neither keeps the host up nor is slept past; one with room, and one whose window could not
// be read, is owed now, and one still to come is owed at its time.
func TestASlotTheWindowHoldsIsOwedWhenItHasRoom(t *testing.T) {
	t.Parallel()

	due, room := idleNow.Add(-time.Minute), idleNow.Add(40*time.Minute)
	sooner, later := room.Add(-time.Minute), idleNow.Add(time.Hour)

	for name, c := range map[string]struct {
		next, room, owed time.Time
		err              error
		want, wantRoom   time.Time
		stop             bool
	}{
		"held":            {next: due, room: room, owed: room, want: room, wantRoom: room, stop: true},
		"another sooner":  {next: due, room: room, owed: sooner, want: sooner, wantRoom: room, stop: true},
		"with room":       {next: due, want: due},
		"window not read": {next: due, room: room, owed: room, err: errors.New("boom"), want: due},
		"still to come":   {next: later, room: room, owed: room, want: later, stop: true},
	} {
		ledger := quietLedger(`{"state":"none"}`, true)
		ledger.l.NextKeepAlive, ledger.room, ledger.owed, ledger.heldErr = c.next, c.room, c.owed, c.err

		j := idleJudgeOver(ledger, &bytes.Buffer{})
		// AS AN EARLIER OBSERVATION LEFT IT.
		j.window, j.perWindow, j.heldRoom = 30*time.Minute, 7, idleNow

		f := j.facts(t.Context(), nil)
		v := idlestop.Judge(f, j.after)

		if !f.NextKeepAlive.Equal(c.want) || v.Stop != c.stop || !j.heldRoom.Equal(c.wantRoom) {
			t.Errorf("%s: owed at %s with room at %s, want %s and %s; the verdict is %+v, want stop %t", name,
				f.NextKeepAlive, j.heldRoom, c.want, c.wantRoom, v, c.stop)
		}

		if len(ledger.heldOf) != 1 || ledger.heldOf[0] != "7 in 30m0s" {
			t.Errorf("%s: the window was asked %v", name, ledger.heldOf)
		}
	}

	// A SESSION THAT FILLS THE WINDOW AS IT IS READ is one the ledger is seen to hold.
	ledger := quietLedger(`{"state":"none"}`, true)
	ledger.l.NextKeepAlive, ledger.room, ledger.owed = due, room, room
	ledger.onHold = func() { ledger.l.OpenSessions = 1 }

	j := idleJudgeOver(ledger, &bytes.Buffer{})
	if v := idlestop.Judge(j.facts(t.Context(), nil), j.after); v.Stop {
		t.Errorf("with a session started as the window was read the verdict is %+v, want the host up", v)
	}
}

// THE JUDGE ASKS OF THE CAP THE CONFIGURATION SETS, and of none with keep-alives off.
func TestTheJudgesCapIsTheConfigurations(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Server: &config.ServerConfig{Browsers: &config.BrowsersConfig{}}}
	if fires, _, _ := keepAliveCap(cfg); fires {
		t.Error("a control plane with no contexts fires keep-alives")
	}

	cfg.Server.Browsers.Contexts = &config.BrowserContextsConfig{}
	if fires, _, _ := keepAliveCap(cfg); fires {
		t.Error("a control plane with no keep-alives fires them")
	}

	cfg.Server.Browsers.Contexts.KeepAlive = &config.BrowserKeepAliveConfig{Window: "30m", MaxPerWindow: 7}
	if fires, window, n := keepAliveCap(cfg); !fires || window != 30*time.Minute || n != 7 {
		t.Errorf("the cap reads %t, %d in %s; want 7 in 30m", fires, n, window)
	}
}
