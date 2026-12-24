package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/awsinstance"
	"github.com/billet-dev/billet/internal/awsscheduler"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/idlestop"
	"github.com/billet-dev/billet/internal/idlestopmark"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/wirecert"
)

// stopRig is a controller's idle stop over fakes that keep what it did in order: the
// exclusion, its record and cordon, the wake, the stop, and every wait.
type stopRig struct {
	// heldRoom is what the last stop begun said the cap holds its slots until.
	heldRoom time.Time
	t        *testing.T
	now      time.Time
	idle     *fakeIdleLedger
	plane    fakePlane
	edge     *mutableActivity
	record   *alloc.IdleStop
	events   []string
	slept    []time.Duration
	log      bytes.Buffer

	// What the fakes answer.
	held      bool
	beginErr  error
	createErr error
	getErr    error
	getOther  bool
	stopErrs  []error
	boot      string
	// stoppedAt is when EC2 was last asked to stop the host.
	stoppedAt time.Time
	// liftedAt and unmarkedAt are when the stop's cordon was lifted and its host's record removed.
	liftedAt, unmarkedAt time.Time
	// claimReport says the node answers each question of its claim on its next report; claimHeld,
	// once set, says its reports are of a claim held.
	claimReport bool
	claimHeld   int
	// onSleep runs after each sleep, with the duration slept, before it returns.
	onSleep func(d time.Duration)
	// onAdvance runs once the record moves to a phase, before the move returns.
	onAdvance func(to string)
	// shutdownOnLand ends the stop's wait for the host to stop, as its shutdown would.
	shutdownOnLand bool
	// beginTakes is how long the stop's record takes to commit, its cordon's time read before.
	beginTakes time.Duration
	// lock is the authority lock the exclusion lends; backedUpWith the one the backup was handed.
	lock, backedUpWith *wirecert.AuthorityLock
	// backupErr is what the backup answers, and backupTakes how long it takes.
	backupErr   error
	backupTakes time.Duration
	// backupBound is how long the backup's context had left when it began, zero for none.
	backupBound time.Duration
	// endErr fails the ledger's end of a stop.
	endErr error
	// marked is whether the host's record of a stop is there, and mark what it says; markErr fails
	// its write and removeErr its removal.
	marked    bool
	mark      idlestopmark.Mark
	markErr   error
	removeErr error
	// unlinkedErr is a removal that took the record away and could not flush it; readErr is what a
	// read of the record answers; removes counts the removals asked.
	unlinkedErr error
	readErr     error
	removes     int
	// landedErr is a write whose record landed and whose flush failed, once; flushErr fails a flush
	// and flushes counts the flushes asked.
	landedErr error
	flushErr  error
	flushes   int
	// appeared is something put at the record's name after it was read, which only a write that
	// replaces would write over.
	appeared bool
	// backupOutlives is a backup that answers success only once its bound has passed.
	backupOutlives bool
	// backupDropsWake is a wake deleted by someone else while the backup ran, and
	// backupReplacesWake one replaced by another's.
	backupDropsWake, backupReplacesWake bool

	written   []awsscheduler.Wake
	schedule  *awsscheduler.Wake
	createdAt time.Time
	deleted   []string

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
		lock: &wirecert.AuthorityLock{},
		t:    t, now: idleNow, idle: quietLedger(`{"state":"none"}`, true),
		plane: fakePlane{"host": inContact(3)}, edge: &mutableActivity{last: idleNow.Add(-15 * time.Minute)},
		boot: "boot-1", claimReport: true, shutdownOnLand: true,
	}

	ref := &edgeActivityRef{}
	ref.store(r.edge, make(chan struct{}))

	clock := func() time.Time { return r.now }
	log := slog.New(slog.NewTextHandler(&r.log, nil))

	r.s = &idleStopper{
		judge: &idleJudge{
			keepAlives: true, ledger: r.idle, plane: r.plane, edge: ref, after: 15 * time.Minute,
			now: clock, started: idleNow.Add(-15 * time.Minute), log: log,
		},
		mayStop: true, ledger: r, wake: r, ec2: r, marks: (*rigMarks)(r),
		cfg: config.IdleStopWakeConfig{
			Role: "arn:aws:iam::123456789012:role/wake", Group: "billet", Prefix: "dev-wake",
			DeadLetter: "arn:aws:sqs:us-west-2:123456789012:wake-dlq",
		},
		exclusion: func(context.Context) (func() error, *wirecert.AuthorityLock, error) {
			if r.held {
				return nil, nil, errors.New("held by another command")
			}

			r.events = append(r.events, "exclusion")

			return func() error { r.events = append(r.events, "release"); return nil }, r.lock, nil
		},
		backup: func(ctx context.Context, lock *wirecert.AuthorityLock) (string, error) {
			r.events = append(r.events, "backup")
			r.backedUpWith = lock

			if r.backupDropsWake {
				r.schedule = nil
			}

			if r.backupReplacesWake {
				replaced := *r.schedule
				replaced.At = replaced.At.Add(time.Hour)
				r.schedule = &replaced
			}

			if r.backupOutlives {
				<-ctx.Done()

				return "archive-1", nil
			}

			if dl, ok := ctx.Deadline(); ok {
				r.backupBound = time.Until(dl)
			}

			if r.backupTakes > 0 {
				r.advance(r.backupTakes)
			}

			return "archive-1", r.backupErr
		},
		instance: func(context.Context) (string, error) { return "i-0123456789abcdef0", nil },
		// STARTED LONG BEFORE ANY STOP, unless a test says otherwise.
		instanceStarted: func(context.Context) (string, time.Time, error) {
			return "i-0123456789abcdef0", idleNow.Add(-24 * time.Hour), nil
		},
		bootID: func() (string, error) { return r.boot, nil },
		now:    clock, started: idleNow.Add(-15 * time.Minute),
		sleep: r.sleep,
		log:   log,
	}

	return r
}

// advance moves the rig's clock, and with it the node's reports.
func (r *stopRig) advance(d time.Duration) {
	r.now = r.now.Add(d)

	if question := r.plane["host"+askedOf].ClaimAnswered; r.claimReport && question != "" {
		c := r.plane["host"]
		if r.claimHeld == 0 && !c.ClaimRefused {
			c.ClaimAnswered = question
		} else {
			c.ClaimAnswered, c.ClaimRefused = "", true
		}

		r.plane["host"] = c
	}
}

func (r *stopRig) sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	r.slept = append(r.slept, d)
	r.advance(d)

	if r.onSleep != nil {
		r.onSleep(d)
	}

	if d == idleLandWithin && r.shutdownOnLand {
		return context.Canceled
	}

	return nil
}

// The fake ledger of the stop's record: one at a time, its cordon, by time and actor, in the
// judge's ledger.

func (r *stopRig) BeginIdleStop(_ context.Context, plan alloc.IdleStopPlan) (alloc.IdleStop, error) {
	if r.beginErr != nil {
		return alloc.IdleStop{}, r.beginErr
	}

	if r.record != nil {
		return alloc.IdleStop{}, alloc.ErrIdleStopUnderWay
	}

	at := r.now.Format(time.RFC3339Nano)
	st := alloc.IdleStop{
		Phase: alloc.IdleStopCordoned, Node: plan.Node, CordonedAt: at, Schedule: plan.Schedule, Group: plan.Group,
		WakeAt: plan.WakeAt, Instance: plan.Instance, BootID: plan.BootID, Epoch: 1, BeganAt: at,
	}
	r.record = &st
	r.heldRoom = plan.HeldRoom
	r.idle.l.Cordons = append(r.idle.l.Cordons, alloc.IdleCordon{Node: plan.Node, CordonedAt: at, Actor: alloc.IdleStopActor})
	r.events = append(r.events, "begin")
	r.advance(r.beginTakes)

	return st, nil
}

// owns says the stop's own cordon stands.
func (r *stopRig) owns(s alloc.IdleStop) bool {
	return slices.Contains(r.idle.l.Cordons, alloc.IdleCordon{Node: s.Node, CordonedAt: s.CordonedAt, Actor: alloc.IdleStopActor})
}

func (r *stopRig) AdvanceIdleStop(_ context.Context, s alloc.IdleStop, to string) (alloc.IdleStop, error) {
	if r.record == nil || r.record.BeganAt != s.BeganAt || r.record.Phase != s.Phase || !r.owns(s) {
		return s, alloc.ErrIdleStopGone
	}

	r.record.Phase = to
	s.Phase = to
	r.events = append(r.events, "advance "+to)

	if r.onAdvance != nil {
		r.onAdvance(to)
	}

	return s, nil
}

func (r *stopRig) EndIdleStop(ctx context.Context, s alloc.IdleStop) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}

	if r.endErr != nil {
		return false, r.endErr
	}

	if r.record == nil || r.record.BeganAt != s.BeganAt {
		return false, alloc.ErrIdleStopGone
	}

	r.record = nil
	lifted := r.owns(s)
	r.idle.l.Cordons = slices.DeleteFunc(r.idle.l.Cordons, func(c alloc.IdleCordon) bool {
		return c == alloc.IdleCordon{Node: s.Node, CordonedAt: s.CordonedAt, Actor: alloc.IdleStopActor}
	})
	r.events = append(r.events, "end")
	r.liftedAt = r.now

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

	if r.schedule == nil || r.schedule.Name != name || r.schedule.Group != group {
		return awsscheduler.Schedule{}, awsscheduler.ErrNotFound
	}

	w := *r.schedule
	if r.getOther {
		w.At = w.At.Add(time.Hour)
	}

	return awsscheduler.ScheduleOf(w), nil
}

func (r *stopRig) Delete(_ context.Context, name, group string) error {
	r.events = append(r.events, "delete")
	r.deleted = append(r.deleted, group+"/"+name)

	if r.schedule == nil || r.schedule.Name != name || r.schedule.Group != group {
		return awsscheduler.ErrNotFound
	}

	r.schedule = nil

	return nil
}

// The fake EC2: each ask answers the next of stopErrs, then acceptance.

func (r *stopRig) Stop(_ context.Context, instance string) (string, error) {
	r.events = append(r.events, "stop "+instance)
	r.stoppedAt = r.now

	if len(r.stopErrs) > 0 {
		err := r.stopErrs[0]
		r.stopErrs = r.stopErrs[1:]

		return "", err
	}

	return "stopping", nil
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

// undoneFor asserts the stop was undone, saying why.
func (r *stopRig) undoneFor(why string) {
	r.t.Helper()

	if !strings.Contains(r.log.String(), "the idle stop is undone") || !strings.Contains(r.log.String(), why) {
		r.t.Errorf("the undo did not say %q:\n%s", why, r.log.String())
	}
}

const askStop = "get, stop i-0123456789abcdef0"

// A STOP CARRIED THROUGH (#2256 part B2): the exclusion, the record with its cordon, a claim the
// node read after the cordon, the wake written and read back, each phase recorded before the
// next step, EC2 asked last, and the exclusion released; the wake is the verdict's, at this
// instance, by the configured role, group and prefix, and the record stays for the next start.
func TestAStopIsCarriedThroughInItsOrder(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	v := r.verdict()
	r.s.once(t.Context())

	want := "exclusion, mark, begin, create, get, advance wake_written, backup, get, advance stop_asked, " + askStop + ", release"
	if got := r.said(); got != want {
		t.Fatalf("the stop did\n  %s\nwant\n  %s\n%s", got, want, r.log.String())
	}

	// A NEW QUESTION EACH PROOF (#2346): after the cordon, once the wake is written, and before EC2
	// is asked.
	if asked := r.plane["host"+askedOf].Epoch; asked != 3 {
		t.Errorf("the node was asked %d questions, want one for each of three proofs", asked)
	}

	w := r.written[0]
	if len(r.written) != 1 || !w.At.Equal(v.Wake) || w.Instance != "i-0123456789abcdef0" || w.RoleARN != r.s.cfg.Role ||
		w.Group != "billet" || w.DeadLetterARN != r.s.cfg.DeadLetter || !strings.HasPrefix(w.Name, "dev-wake-") ||
		len(w.Name) != len("dev-wake")+config.IdleWakeSuffixLen || w.Retries != awsscheduler.MaxRetries ||
		w.MaxAge != idleWakeAge {
		t.Errorf("the wakes written are %+v, want the verdict's wake %s for this instance", r.written, v.Wake)
	}

	if r.record == nil || r.record.Phase != alloc.IdleStopStopAsked || r.record.Schedule != w.Name ||
		r.record.Group != "billet" || r.record.BootID != "boot-1" || r.schedule == nil || len(r.idle.l.Cordons) != 1 {
		t.Errorf("after the stop the record is %+v, the wake %v and the cordons %v; want all kept for the next start",
			r.record, r.schedule, r.idle.l.Cordons)
	}

	if last := r.slept[len(r.slept)-1]; last != idleLandWithin {
		t.Errorf("after the ask the stop waited %s, want %s for the host to stop", last, idleLandWithin)
	}

	if r.backedUpWith != r.lock || r.lock == nil {
		t.Errorf("the backup was handed %p, want the exclusion's own lock %p", r.backedUpWith, r.lock)
	}

	if r.s.backupWithin != 0 || r.backupBound <= 0 || r.backupBound > idleBackupWithin {
		t.Errorf("the backup ran with %s left, want at most %s", r.backupBound, idleBackupWithin)
	}
}

// A HOST STOPS WITH A SLOT THE CAP HOLDS (#2535), woken for the moment there is room, which its record
// carries, so a host back too late for it says so.
func TestAStopWithAHeldSlotRecordsWhenItHasRoom(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	room := r.now.Add(2 * time.Hour)
	r.idle.l.NextKeepAlive, r.idle.room, r.idle.owed = r.now.Add(-time.Minute), room, room

	r.s.once(t.Context())

	if !strings.HasSuffix(r.said(), askStop+", release") {
		t.Fatalf("the stop did %s\n%s", r.said(), r.log.String())
	}

	if !r.heldRoom.Equal(room) || !r.written[0].At.Equal(room.Add(-idlestop.StartupLead)) {
		t.Errorf("the stop held its slots until %s and wakes at %s, want %s and its lead before", r.heldRoom,
			r.written[0].At, room)
	}
}

// A STOP THAT CANNOT GO ON BEFORE EC2 IS ASKED IS UNDONE WHOLE: its cordon lifted, its record
// forgotten, its wake deleted where one may have been written, EC2 never asked, each for the
// reason it says.
func TestAStopThatCannotGoOnIsUndoneWhole(t *testing.T) {
	t.Parallel()

	const (
		afterBackup = "exclusion, mark, begin, create, get, advance wake_written, backup, get, delete, end, unmark, release"
		beforeWake  = "exclusion, mark, begin, end, unmark, release"
		// A WAKE NOT PROVED THE STOP'S OWN IS LEFT: the undo reads it again and deletes nothing it
		// cannot describe as the one it wrote.
		afterGet   = "exclusion, mark, begin, create, get, get, end, unmark, release"
		afterWake  = "exclusion, mark, begin, create, get, advance wake_written, get, delete, end, unmark, release"
		afterAsked = "exclusion, mark, begin, create, get, advance wake_written, backup, get, advance stop_asked, get, get, delete, end, unmark, release"
	)

	for name, c := range map[string]struct {
		change func(r *stopRig)
		want   string
		why    string
	}{
		"no claim read after the cordon": {func(r *stopRig) { r.claimReport = false }, beforeWake,
			"the node reported no upgrade claim it read since it was asked"},
		"a request while it waits for the claim": {func(r *stopRig) {
			r.onSleep = func(time.Duration) { r.edge.last = r.now }
		}, beforeWake, "the edge served a request"},
		"a request in flight while it waits": {func(r *stopRig) {
			r.onSleep = func(time.Duration) { r.edge.n = 1 }
		}, beforeWake, "the edge served a request"},
		"a session on the second look": {func(r *stopRig) {
			r.onSleep = func(time.Duration) { r.idle.l.OpenSessions = 1 }
		}, beforeWake, "not idle on a second look: [session]"},
		"its cordon lifted by an operator": {func(r *stopRig) {
			r.onSleep = func(time.Duration) { r.idle.l.Cordons = nil }
		}, beforeWake, "not idle on a second look: [operator]"},
		"work due before its wake on the second look": {func(r *stopRig) {
			r.onSleep = func(time.Duration) {
				if r.idle.l.NextWebhook.IsZero() {
					r.idle.l.NextWebhook = r.now.Add(30 * time.Minute)
				}
			}
		}, beforeWake, "work came due before the wake the stop recorded"},
		"a wake not read back": {func(r *stopRig) { r.getErr = awsscheduler.ErrNotFound }, afterGet,
			"the wake could not be read back"},
		"a wake read back as another": {func(r *stopRig) { r.getOther = true }, afterGet,
			"the wake read back is not the one written"},
		"a session once the wake is written": {func(r *stopRig) {
			r.onAdvance = func(to string) {
				if to == alloc.IdleStopWakeWritten {
					r.idle.l.OpenSessions = 1
				}
			}
		}, afterWake, "not idle on a second look: [session]"},
		"a held claim kept once the wake is written": {func(r *stopRig) {
			r.onAdvance = func(to string) {
				if to == alloc.IdleStopWakeWritten {
					// THE LEDGER STILL SAYS NONE, while the node answers held.
					r.claimHeld = 1
				}
			}
		}, afterWake, "the node said its host's upgrade claim is held, or could not be read"},
		"a final edge read past the bound": {func(r *stopRig) {
			r.onAdvance = func(to string) {
				if to == alloc.IdleStopWakeWritten {
					// THE CLAIM'S TWO EDGE READS AND THE JUDGE'S QUICK, THE LAST ONE SLOW, its answer still quiet.
					ref := &edgeActivityRef{}
					ref.store(&slowEdge{mutableActivity: r.edge, r: r, quick: 3}, make(chan struct{}))
					r.s.judge.edge = ref
				}
			}
		}, afterWake, "the second look took too long to judge"},
		"a second look that took too long": {func(r *stopRig) {
			r.onAdvance = func(to string) {
				if to == alloc.IdleStopWakeWritten {
					// EACH READ OF THE PLANE WITHIN THE JUDGE'S OWN BOUND, AND THE LOOK BEYOND IT.
					r.s.judge.plane = laggingPlane{fakePlane: r.plane, r: r}
				}
			}
		}, afterWake, "the second look took too long to judge"},
		"a node that answers no more once the wake is written": {func(r *stopRig) {
			r.onAdvance = func(to string) {
				if to == alloc.IdleStopWakeWritten {
					// ITS LAST ANSWER STILL STANDS, and proves nothing of a question asked since.
					r.claimReport = false
				}
			}
		}, afterWake, "the node reported no upgrade claim it read since it was asked"},
		"a backup that failed": {func(r *stopRig) { r.backupErr = errors.New("the bucket refused the upload") },
			afterBackup, "the deployment could not be backed up off the host: the bucket refused the upload"},
		"a wake gone while the backup ran": {func(r *stopRig) { r.backupDropsWake = true },
			"exclusion, mark, begin, create, get, advance wake_written, backup, get, get, end, unmark, release",
			"the wake could not be read again"},
		// ANOTHER'S WAKE IS KEPT: the stop undoes itself and deletes nothing it did not write.
		"a wake replaced while the backup ran": {func(r *stopRig) { r.backupReplacesWake = true },
			"exclusion, mark, begin, create, get, advance wake_written, backup, get, get, end, unmark, release",
			"the wake read again is not the one written"},
		"a backup that answered after its bound": {func(r *stopRig) {
			r.backupOutlives = true
			r.s.backupWithin = time.Millisecond
		}, afterBackup, "the deployment could not be backed up off the host: context deadline exceeded"},
		"a backup that ate the wake's lead": {func(r *stopRig) {
			// THE DUE WORK GONE, so the judge's own wake is a day off, while the recorded wake is
			// within its lead once the backup has run.
			r.idle.l.NextWebhook = idleNow.Add(18 * time.Minute)
			r.backupTakes = 4 * time.Minute
			r.onAdvance = func(to string) {
				if to == alloc.IdleStopWakeWritten {
					r.idle.l.NextWebhook = time.Time{}
				}
			}
		}, afterAsked, "the wake the stop recorded is too near"},
		"a request as the stop is recorded asked": {func(r *stopRig) {
			r.onAdvance = func(to string) {
				if to == alloc.IdleStopStopAsked {
					r.edge.last = r.now.Add(time.Second)
				}
			}
		},
			// SEEN AS THE NODE'S ANSWER IS WAITED FOR, before the wake is read again.
			"exclusion, mark, begin, create, get, advance wake_written, backup, get, advance stop_asked, get, delete, end, unmark, release",
			"the edge served a request while the host was stopping"},
		"its wake too near once the ask is recorded": {func(r *stopRig) {
			r.idle.l.NextWebhook = idleNow.Add(18 * time.Minute)
			r.onAdvance = func(to string) {
				if to == alloc.IdleStopStopAsked {
					// THE DUE WORK GONE, so the judge's own wake is a day off, and a write that
					// stalled four minutes leaves the recorded wake within its lead.
					r.idle.l.NextWebhook = time.Time{}
					r.advance(4 * time.Minute)
				}
			}
		}, afterAsked, "the wake the stop recorded is too near"},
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

			r.undoneFor(c.why)

			// A SCHEDULE NOT PROVED THE STOP'S OWN is the one thing an undo leaves: another's under its
			// name, or one Scheduler answered as other than written or not at all.
			theirs := slices.Contains([]string{"a wake replaced while the backup ran", "a wake not read back",
				"a wake read back as another"}, name)

			if r.record != nil || (r.schedule != nil) != theirs || len(r.idle.l.Cordons) != 0 {
				t.Errorf("after the undo the record is %+v, the wake %v and the cordons %v; want none left but "+
					"another's wake (%t)", r.record, r.schedule, r.idle.l.Cordons, theirs)
			}
		})
	}
}

// AN OPERATOR'S CORDON TAKEN IN THE STOP'S PLACE IS THEIRS: the stop is undone, and lifts
// nothing.
func TestAnOperatorsCordonInTheStopsPlaceStays(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	r.verdict()

	operator := alloc.IdleCordon{Node: "host", CordonedAt: "later", Actor: "operator"}
	r.onSleep = func(time.Duration) { r.idle.l.Cordons = []alloc.IdleCordon{operator} }
	r.s.once(t.Context())

	if got := r.said(); got != "exclusion, mark, begin, end, unmark, release" {
		t.Fatalf("the stop did %s", got)
	}

	r.undoneFor("not idle on a second look: [operator]")

	if !slices.Equal(r.idle.l.Cordons, []alloc.IdleCordon{operator}) {
		t.Errorf("the operator's cordon reads %v after the stop's undo", r.idle.l.Cordons)
	}
}

// A WAKE WHOSE CREATE WAS ANSWERED BADLY IS THE READ'S TO JUDGE: one Scheduler holds as written
// goes on, and the stop with it.
func TestAWakeWhoseCreateAnswerWasLostIsReadBack(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	r.verdict()
	r.createErr = errWroteButAnswered
	r.s.once(t.Context())

	if !strings.Contains(r.said(), askStop) || r.record == nil {
		t.Fatalf("a wake read back as written after a lost answer did not go on: %s\n%s", r.said(), r.log.String())
	}
}

// ONCE EC2 WAS ASKED, ITS WAKE IS NEVER DELETED, whatever EC2 answered: not even a refusal after
// an answer lost proves nothing was done. Each ask comes only after the whole proof again, so a
// request between two asks ends the asking; and a host that still runs past the bound lifts its
// cordon and keeps its wake, which starts a running host to no effect.
func TestOnceEC2WasAskedTheWakeIsKept(t *testing.T) {
	t.Parallel()

	unknown := errors.New("awsinstance: the connection ended")
	refused := &awsinstance.APIError{Status: 403, Code: "UnauthorizedOperation"}

	for name, c := range map[string]struct {
		errs      []error
		onSleep   func(r *stopRig, d time.Duration)
		asks      int
		gaveUpFor string
	}{
		"accepted":                    {nil, nil, 1, ""},
		"accepted on a second ask":    {[]error{unknown}, nil, 2, ""},
		"never answered":              {[]error{unknown, unknown, unknown}, nil, 3, ""},
		"lost, then refused":          {[]error{unknown, refused, refused}, nil, 3, ""},
		"refused at once":             {[]error{refused, refused, refused}, nil, 3, ""},
		"a throttle without its code": {[]error{&awsinstance.APIError{Status: 429}, unknown, unknown}, nil, 3, ""},
		"a node that answers no more after an ask": {[]error{unknown}, func(r *stopRig, d time.Duration) {
			if d == idleAskApart {
				r.claimReport = false
			}
		}, 1, "the node reported no upgrade claim it read since it was asked"},
		"a request between two asks": {[]error{unknown}, func(r *stopRig, d time.Duration) {
			if d == idleAskApart {
				r.edge.last = r.now
			}
		}, 1, "the edge served a request while the host was stopping"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newStopRig(t)
			r.verdict()
			r.stopErrs = c.errs
			r.shutdownOnLand = false

			if c.onSleep != nil {
				r.onSleep = func(d time.Duration) { c.onSleep(r, d) }
			}

			r.s.once(t.Context())

			if got := strings.Count(r.said(), askStop); got != c.asks {
				t.Errorf("EC2 was asked %d times, want %d: %s", got, c.asks, r.said())
			}

			if strings.Contains(r.said(), "delete") || r.schedule == nil {
				t.Fatalf("a stop EC2 was asked for lost its wake: %s\n%s", r.said(), r.log.String())
			}

			if landing := r.liftedAt.Sub(r.stoppedAt); landing != idleLandWithin || r.unmarkedAt.Before(r.liftedAt) {
				t.Errorf("the cordon was held %s after EC2 was last asked, want its landing bound %s: waited %v",
					landing, idleLandWithin, r.slept)
			}

			if !strings.HasSuffix(r.said(), "end, unmark, release") || r.record != nil || len(r.idle.l.Cordons) != 0 {
				t.Errorf("a host still running past the bound kept its cordon or record: %s, %+v", r.said(), r.record)
			}

			// CHARGED AS A TRY, or a host EC2 never stops is cordoned again at every judgement.
			if r.s.tries != 1 || !r.s.nextTry.Equal(r.now.Add(idleRetryAfter)) {
				t.Errorf("a stop EC2 did not carry out was charged %d tries, the next at %s; want one, and %s on from %s",
					r.s.tries, r.s.nextTry, idleRetryAfter, r.now)
			}

			if c.gaveUpFor != "" && !strings.Contains(r.log.String(), c.gaveUpFor) {
				t.Errorf("the stop did not say why it asked no more:\n%s", r.log.String())
			}
		})
	}
}

// NOR WITH ITS WAKE GONE AS THE NODE'S LAST ANSWER WAS WAITED FOR (#2346): the wake is read once the
// node has answered, right before EC2 is asked, which it then never is.
func TestAWakeGoneDuringTheLastClaimStopsTheAsk(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	r.verdict()

	asking := false
	r.onAdvance = func(to string) { asking = asking || to == alloc.IdleStopStopAsked }
	r.onSleep = func(time.Duration) {
		if asking {
			r.schedule = nil
		}
	}
	r.s.once(t.Context())

	if strings.Contains(r.said(), "stop i-") {
		t.Errorf("EC2 was asked to stop a host whose wake was gone: %s", r.said())
	}

	r.undoneFor("the wake could not be read again")
}

// busyPlane is the rig's plane, giving no word on its at'th read.
type busyPlane struct {
	fakePlane
	at, reads int
}

func (b *busyPlane) ContactOf(name string) (nodeplane.Contact, bool) {
	b.reads++
	if b.reads == b.at {
		return nodeplane.Contact{}, false
	}

	return b.fakePlane.ContactOf(name)
}

// A NODE THAT CAN BE ASKED NOTHING IS NEVER CORDONED (#2346): one on an older wire can prove nothing,
// so the stop begins nothing; and one that registers again, or on such a wire, as it is asked ends the
// stop at once rather than holding its cordon for the whole wait.
func TestANodeThatCannotBeAskedIsNotWaitedFor(t *testing.T) {
	t.Parallel()

	older := newStopRig(t)
	older.verdict()
	c := older.plane["host"]
	c.Asked = false
	older.plane["host"] = c
	older.s.once(t.Context())
	older.s.once(t.Context())

	if got := older.said(); got != "" || older.record != nil || older.s.tries != 0 {
		t.Errorf("a stop of a node on an older wire did %q, recording %+v, %d tries charged; want nothing begun", got,
			older.record, older.s.tries)
	}

	if n := strings.Count(older.log.String(), "on a release that cannot be asked"); n != 1 {
		t.Errorf("a node on an older wire was said so %d times over two judgements, want once", n)
	}

	// UPGRADED, IT IS STOPPED ON THE NEXT JUDGEMENT, no try charged against it.
	c.Asked = true
	older.plane["host"] = c
	older.s.once(t.Context())

	if !strings.Contains(older.said(), askStop) {
		t.Errorf("once its node could be asked, the next judgement did %q; want the host stopped", older.said())
	}

	// A PLANE BUSY AS IT IS ASKED is asked again on the next judgement, not after a failed stop's wait.
	busy := newStopRig(t)
	busy.verdict()
	reads := &busyPlane{fakePlane: busy.plane, at: 2}
	busy.s.judge.plane = reads
	busy.s.once(t.Context())

	if got := busy.said(); got != "" || busy.s.tries != 0 {
		t.Fatalf("a plane busy after the judgement: the stop did %q, %d tries charged; want nothing begun", got,
			busy.s.tries)
	}

	busy.s.once(t.Context())

	if !strings.Contains(busy.said(), askStop) {
		t.Errorf("the judgement after a busy plane did %q; want the host stopped", busy.said())
	}

	// A NODE THAT WITHDRAWS AS THE HOST'S OWN IDENTITY IS READ is found before anything is written.
	gone := newStopRig(t)
	gone.verdict()

	node, identity := gone.plane["host"], gone.s.instance
	gone.s.instance = func(ctx context.Context) (string, error) {
		delete(gone.plane, "host")

		return identity(ctx)
	}
	gone.s.once(t.Context())

	if got := gone.said(); got != "exclusion, release" || gone.record != nil || gone.s.tries != 0 {
		t.Errorf("a node withdrawn as the stop began: it did %q, recording %+v, %d tries charged; want nothing begun",
			got, gone.record, gone.s.tries)
	}

	gone.plane["host"], gone.s.instance = node, identity
	gone.s.once(t.Context())

	if !strings.Contains(gone.said(), askStop) {
		t.Errorf("the judgement after the node came back did %q; want the host stopped", gone.said())
	}

	// AND ONE THAT REGISTERS AGAIN AS IT IS READ, or is registering, its last epoch held meanwhile: what
	// judged it idle was another registration's word.
	for what, change := range map[string]func(c *nodeplane.Contact){
		"registered again":  func(c *nodeplane.Contact) { c.Epoch++ },
		"registering again": func(c *nodeplane.Contact) { c.InContact = false },
	} {
		again := newStopRig(t)
		again.verdict()

		identity := again.s.instance
		again.s.instance = func(ctx context.Context) (string, error) {
			c := again.plane["host"]
			change(&c)
			again.plane["host"] = c

			return identity(ctx)
		}
		again.s.once(t.Context())

		if got := again.said(); got != "exclusion, release" || again.record != nil || again.s.tries != 0 {
			t.Errorf("a node %s as the stop began: it did %q, recording %+v, %d tries charged; want nothing begun", what,
				got, again.record, again.s.tries)
		}

		if strings.Contains(again.log.String(), "cannot be asked") {
			t.Errorf("a node %s was called one of an older release:\n%s", what, again.log.String())
		}
	}

	// A RECORD THAT WOULD NOT OUTLAST ITS BOOT IS NO RECORD (#2413): on a filesystem apart from the
	// root's, none is written and no stop begins.
	// THE SAME STOP GOES ON WHERE THE DIRECTORY IS ON ITS ROOT'S, so it is the filesystem that refused it.
	for _, on := range []bool{false, true} {
		apart, dir := newStopRig(t), t.TempDir()
		apart.verdict()
		apart.boot = "8b1e2c4a-3f5d-4e6b-9a7c-0d1e2f3a4b5c"

		apart.s.marks = dirMarks{dir: dir, root: "/dev"}
		if on {
			apart.s.marks = dirMarks{dir: dir, root: dir}
		}

		apart.s.once(t.Context())

		if _, found, err := idlestopmark.Read(dir); found != on || err != nil || strings.Contains(apart.said(), askStop) != on ||
			strings.Contains(apart.log.String(), "on a filesystem apart from") == on {
			t.Errorf("a record's directory on its root's filesystem %t: the stop did %q, the record found %t (%v):\n%s", on,
				apart.said(), found, err, apart.log.String())
		}
	}

	for name, change := range map[string]func(c *nodeplane.Contact){
		"registered again":          func(c *nodeplane.Contact) { c.Epoch++ },
		"back on an older wire now": func(c *nodeplane.Contact) { c.Asked = false },
	} {
		r := newStopRig(t)
		r.verdict()
		r.claimReport = false
		r.onSleep = func(time.Duration) {
			c := r.plane["host"]
			change(&c)
			r.plane["host"] = c
		}
		r.s.once(t.Context())

		if len(r.slept) != 1 {
			t.Errorf("%s: the stop waited %v before it gave up, want one poll", name, r.slept)
		}

		r.undoneFor("the node registered again as the stop asked it for its host's upgrade claim")
	}
}

// NO ASK WITHOUT ITS WAKE (#2256 part D): a wake gone or replaced between two asks of EC2 ends the
// asking, since a host stopped with nothing to start it again stays stopped; what was asked already
// still lands, the stop deleting nothing.
func TestNoAskOfEC2GoesWithoutItsWake(t *testing.T) {
	t.Parallel()

	for name, gone := range map[string]func(r *stopRig){
		"a wake deleted between two asks": func(r *stopRig) { r.schedule = nil },
		"a wake replaced between two asks": func(r *stopRig) {
			replaced := *r.schedule
			replaced.At = replaced.At.Add(time.Hour)
			r.schedule = &replaced
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newStopRig(t)
			r.verdict()
			r.stopErrs = []error{errors.New("awsinstance: the connection ended")}
			r.shutdownOnLand = false
			r.onSleep = func(d time.Duration) {
				if d == idleAskApart {
					gone(r)
				}
			}

			r.s.once(t.Context())

			if got := strings.Count(r.said(), askStop); got != 1 {
				t.Errorf("EC2 was asked %d times with its wake gone, want once: %s", got, r.said())
			}

			if strings.Contains(r.said(), "delete") {
				t.Errorf("a stop EC2 was asked for deleted a wake: %s", r.said())
			}

			if !strings.Contains(r.log.String(), "the wake could not be read again") &&
				!strings.Contains(r.log.String(), "the wake read again is not the one written") {
				t.Errorf("the stop did not say why it asked no more:\n%s", r.log.String())
			}

			if landing := r.liftedAt.Sub(r.stoppedAt); landing != idleLandWithin || r.unmarkedAt.Before(r.liftedAt) {
				t.Errorf("the cordon was held %s after EC2 was last asked, want its landing bound %s: waited %v",
					landing, idleLandWithin, r.slept)
			}
		})
	}
}

// A LOCK THIS SERVER MAY NOT OPEN IS SAID SO, never as another command's hold: no stop takes it
// until the host is prepared or its ownership repaired, and nothing is recorded.
func TestALockTheServerMayNotOpenIsSaidSo(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	r.verdict()
	r.s.exclusion = func(context.Context) (func() error, *wirecert.AuthorityLock, error) {
		return nil, nil, fmt.Errorf("open the authority lock: %w", fs.ErrPermission)
	}

	r.s.once(t.Context())

	if r.said() != "" || r.record != nil {
		t.Fatalf("a stop whose lock could not be opened did %q", r.said())
	}

	if log := r.log.String(); !strings.Contains(log, "cannot be opened by this server") ||
		strings.Contains(log, "held, by an operator's command") {
		t.Errorf("the stop did not say its lock cannot be opened:\n%s", log)
	}
}

// A STOP REFUSED BEFORE ITS RECORD DOES NOTHING: no cordon, no wake, no stop. So does a verdict
// to stop where the configuration names no wake.
func TestAStopRefusedBeforeItsRecordDoesNothing(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(r *stopRig){
		"the authority held":    func(r *stopRig) { r.held = true },
		"its node cordoned":     func(r *stopRig) { r.beginErr = alloc.ErrIdleStopRefused },
		"another stop recorded": func(r *stopRig) { r.beginErr = alloc.ErrIdleStopUnderWay },
		"no wake configured":    func(r *stopRig) { r.s.mayStop = false },
	} {
		r := newStopRig(t)
		r.verdict()
		change(r)
		r.s.once(t.Context())

		if strings.Contains(r.said(), "create") || strings.Contains(r.said(), "stop i-") || r.record != nil {
			t.Errorf("a stop with %s did %s", name, r.said())
		}

		// NO HOST RECORD LEFT OF A STOP THE LEDGER NEVER BEGAN, while one another stop holds is the
		// ledger's and stays.
		if want := name == "another stop recorded"; r.marked != want {
			t.Errorf("a stop with %s left the host's record %t, want %t: %s", name, r.marked, want, r.said())
		}
	}
}

// THE HOST'S RECORD BRACKETS THE LEDGER'S (#2329): written before a stop is recorded, so the
// converge guard that finds none finds no stop, and removed only once the ledger records none; a
// record that cannot be written begins nothing, a begin refused removes its record, an end the
// ledger did not take keeps it, and a settling pass removes a record the ledger does not back and
// writes one it does.
func TestTheHostsRecordBracketsTheLedgersStop(t *testing.T) {
	t.Parallel()

	t.Run("a record that cannot be written begins nothing", func(t *testing.T) {
		t.Parallel()

		r := newStopRig(t)
		r.verdict()
		r.markErr = errors.New("read-only file system")
		r.s.once(t.Context())

		if got := r.said(); got != "exclusion, mark, release" || r.record != nil {
			t.Errorf("a stop whose record could not be written did %q and recorded %+v", got, r.record)
		}
	})

	t.Run("a begin refused removes its record, and only that", func(t *testing.T) {
		t.Parallel()

		for err, removed := range map[error]bool{
			alloc.ErrIdleStopRefused:                       true,
			alloc.ErrIdleStopUnderWay:                      false,
			errors.New("database disk image is malformed"): false,
		} {
			r := newStopRig(t)
			r.verdict()
			r.beginErr = err
			r.s.once(t.Context())

			if r.marked == removed {
				t.Errorf("a begin answered %v did %q, its record removed %t; want removed %t", err, r.said(), !r.marked,
					removed)
			}
		}
	})

	t.Run("the record names the stop", func(t *testing.T) {
		t.Parallel()

		r := newStopRig(t)
		r.verdict()
		r.s.once(t.Context())

		if !r.mark.Names("boot-1", "i-0123456789abcdef0") {
			t.Errorf("the stop's record names %+v, want this boot's stop of this instance", r.mark)
		}
	})

	t.Run("an end the ledger did not take keeps the record", func(t *testing.T) {
		t.Parallel()

		r := newStopRig(t)
		r.verdict()
		r.claimReport = false
		r.endErr = errors.New("database is locked")
		r.s.once(t.Context())

		if !r.marked || r.record == nil {
			t.Errorf("an end the ledger refused removed the host's record (%t) or the ledger's (%+v): %s", !r.marked,
				r.record, r.said())
		}
	})

	t.Run("a settling pass mends the record by the ledger's", func(t *testing.T) {
		t.Parallel()

		stale := newStopRig(t)
		stale.s.judge, stale.s.mayStop = nil, false
		stale.marked = true
		stale.s.once(t.Context())

		if got := stale.said(); got != "unmark" || stale.marked {
			t.Errorf("a record the ledger does not back: %q, still there %t", got, stale.marked)
		}

		missing := newStopRig(t)
		missing.boot = "boot-1"
		missing.s.started = missing.now
		missing.record = &alloc.IdleStop{Phase: alloc.IdleStopStopAsked, Node: "host", CordonedAt: "c", BeganAt: "c",
			BootID: "boot-1", Instance: "i-0123456789abcdef0", Schedule: "dev-wake-1"}
		missing.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}
		missing.s.once(t.Context())

		if got := missing.said(); got != "mark" || !missing.marked || !missing.mark.Names("boot-1", "i-0123456789abcdef0") {
			t.Errorf("a stop the ledger records with no host record: %q, written %t naming %+v", got, missing.marked,
				missing.mark)
		}

		// A RECORD OF ANOTHER STOP beside the ledger's is never written over: once a stop has had the
		// time to land since this controller started, the ledger's stop is settled and it is removed.
		other := newStopRig(t)
		other.boot = "boot-1"
		other.s.started = other.now.Add(-idleLandWithin)
		other.record = &alloc.IdleStop{Phase: alloc.IdleStopStopAsked, Node: "host", CordonedAt: "c", BeganAt: "c",
			BootID: "boot-1", Instance: "i-0123456789abcdef0", Schedule: "dev-wake-1"}
		other.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}
		other.marked, other.mark = true, idlestopmark.New("boot-0", "i-0123456789abcdef0", other.now)
		other.s.once(t.Context())

		if got := other.said(); got != "end, unmark" || other.marked || other.record != nil {
			t.Errorf("a record of another stop beside the ledger's: %q, still there %t, the ledger's %+v", got,
				other.marked, other.record)
		}

		// A REMOVAL THAT FAILS keeps a controller with nothing to judge settling until it succeeds.
		stuck := newStopRig(t)
		stuck.s.judge, stuck.s.mayStop = nil, false
		stuck.marked, stuck.removeErr = true, errors.New("device busy")

		if done := stuck.s.once(t.Context()); done || !stuck.marked {
			t.Fatalf("a removal that failed ended the settling (%t) or the record (%t)", done, !stuck.marked)
		}

		if done := stuck.s.once(t.Context()); !done || stuck.marked {
			t.Errorf("the next pass did not remove the record (%t) or end the settling (%t)", stuck.marked, done)
		}

		// A REMOVAL THAT TOOK THE RECORD AND COULD NOT FLUSH IT is owed: the next pass flushes it,
		// though the record reads as gone, and removes nothing.
		owed := newStopRig(t)
		owed.s.judge, owed.s.mayStop = nil, false
		owed.marked, owed.unlinkedErr = true, errors.New("input/output error")

		if done := owed.s.once(t.Context()); done || owed.removes != 1 {
			t.Fatalf("a removal whose flush failed ended the settling (%t) after %d removals", done, owed.removes)
		}

		flushed := owed.flushes

		if done := owed.s.once(t.Context()); !done || owed.removes != 1 || owed.flushes != flushed+1 {
			t.Errorf("the owed flush was not paid alone (%d removals, %d flushes after %d) or the settling not "+
				"ended (%t)", owed.removes, owed.flushes, flushed, done)
		}

		if !strings.Contains(owed.log.String(), "removal made durable") {
			t.Errorf("an owed removal made durable was not said:\n%s", owed.log.String())
		}
	})

	// SOMETHING AT THE RECORD'S NAME THAT IS NO RECORD is not billet's to write over or remove (#2329):
	// not as a stop begins, not beside a stop the ledger records, not as one is undone; it is said,
	// and a removal's flush owed is paid without removing it.
	t.Run("what is no record is kept", func(t *testing.T) {
		t.Parallel()

		foreign := fmt.Errorf("%w: not a regular file", idlestopmark.ErrNotARecord)

		idle := newStopRig(t)
		idle.verdict()
		idle.readErr = foreign
		idle.s.once(t.Context())

		if got := idle.said(); strings.Contains(got, "mark") || idle.record != nil || idle.removes != 0 {
			t.Errorf("a stop began beside what is no record: %q, recorded %+v, %d removals", got, idle.record,
				idle.removes)
		}

		recorded := newStopRig(t)
		recorded.boot = "boot-1"
		recorded.s.started = recorded.now
		recorded.record = &alloc.IdleStop{Phase: alloc.IdleStopStopAsked, Node: "host", CordonedAt: "c",
			BeganAt: "c", BootID: "boot-1", Instance: "i-0123456789abcdef0", Schedule: "dev-wake-1"}
		recorded.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}
		recorded.readErr = foreign
		recorded.s.once(t.Context())

		if got := recorded.said(); strings.Contains(got, "mark") || !strings.Contains(recorded.log.String(), "is kept") {
			t.Errorf("what is no record beside the ledger's stop was written over or not said: %q\n%s", got,
				recorded.log.String())
		}

		undone := newStopRig(t)
		undone.s.judge, undone.s.mayStop = nil, false
		undone.record = &alloc.IdleStop{Phase: alloc.IdleStopCordoned, Node: "host", CordonedAt: "c", BeganAt: "c",
			BootID: "boot-1", Instance: "i-0123456789abcdef0", Schedule: "dev-wake-1"}
		undone.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}
		undone.readErr = foreign
		undone.s.once(t.Context())

		if undone.removes != 0 {
			t.Errorf("an undo removed what is no record: %d removals: %s", undone.removes, undone.said())
		}

		owed := newStopRig(t)
		owed.s.judge, owed.s.mayStop = nil, false
		owed.marked, owed.unlinkedErr = true, errors.New("input/output error")
		owed.s.once(t.Context())
		owed.readErr = foreign
		before := owed.flushes

		if done := owed.s.once(t.Context()); !done || owed.removes != 1 || owed.flushes != before+1 {
			t.Errorf("an owed flush beside what is no record: done %t, %d removals, %d flushes; want the flush "+
				"alone", done, owed.removes, owed.flushes)
		}

		if strings.Contains(owed.log.String(), "a converge may begin") {
			t.Errorf("a converge was said to be free to begin beside what still keeps it out:\n%s", owed.log.String())
		}
	})

	// A RECORD THAT COULD NOT BE READ is neither billet's nor another's: nothing is written over or
	// removed, and the settling goes on until it reads, never ending as though settled.
	t.Run("a record that cannot be read is read again", func(t *testing.T) {
		t.Parallel()

		r := newStopRig(t)
		r.s.judge, r.s.mayStop = nil, false
		r.marked = true
		r.readErr = fmt.Errorf("%w: permission denied", idlestopmark.ErrUnreadable)

		if done := r.s.once(t.Context()); done || r.removes != 0 || !r.marked {
			t.Fatalf("a record that could not be read ended the settling (%t) or was removed (%d)", done, r.removes)
		}

		r.readErr = nil

		if done := r.s.once(t.Context()); !done || r.marked {
			t.Errorf("once it read, the record was not removed (%t) or the settling not ended (%t)", r.marked, done)
		}

		write := newStopRig(t)
		write.boot = "boot-1"
		write.s.started = write.now
		write.record = &alloc.IdleStop{Phase: alloc.IdleStopStopAsked, Node: "host", CordonedAt: "c", BeganAt: "c",
			BootID: "boot-1", Instance: "i-0123456789abcdef0", Schedule: "dev-wake-1"}
		write.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}
		write.readErr = fmt.Errorf("%w: input/output error", idlestopmark.ErrUnreadable)
		write.s.once(t.Context())

		if got := write.said(); strings.Contains(got, "mark") {
			t.Errorf("a record that could not be read was written over: %q", got)
		}
	})

	// AN UNBACKED RECORD A START FINDS IS HELD FOR A STOP'S LANDING (#2329): a ledger recovered from
	// before its stop no longer records one EC2 may have been asked for.
	t.Run("an unbacked record a start finds is held while a stop may land", func(t *testing.T) {
		t.Parallel()

		r := newStopRig(t)
		r.s.judge, r.s.mayStop = nil, false
		r.s.started = r.now
		r.marked = true

		if done := r.s.once(t.Context()); done || !r.marked {
			t.Fatalf("an unbacked record a start found was removed (%t) or the settling ended (%t)", !r.marked, done)
		}

		r.now = r.now.Add(idleLandWithin - time.Second)

		r.s.once(t.Context())

		if !r.marked {
			t.Fatal("an unbacked record was removed before a stop had the time to land")
		}

		r.now = r.now.Add(time.Second)

		if done := r.s.once(t.Context()); !done || r.marked {
			t.Errorf("an unbacked record was kept past a stop's landing (%t), or the settling not ended (%t)",
				r.marked, done)
		}
	})

	// A WRITE WHOSE FLUSH FAILED IS FLUSHED AGAIN, never written over itself, until it is proved
	// durable; and a rebuilt record names when the ledger says its stop began.
	t.Run("a record flushed again until it is durable, naming its stop's beginning", func(t *testing.T) {
		t.Parallel()

		began := idleNow.Add(-time.Minute).UTC().Format(time.RFC3339Nano)

		r := newStopRig(t)
		r.boot = "boot-1"
		r.s.started = r.now
		r.record = &alloc.IdleStop{Phase: alloc.IdleStopStopAsked, Node: "host", CordonedAt: "c", BeganAt: began,
			BootID: "boot-1", Instance: "i-0123456789abcdef0", Schedule: "dev-wake-1"}
		r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}
		r.landedErr = errors.New("input/output error")

		r.s.once(t.Context())

		first := r.flushes
		r.flushErr = errors.New("input/output error")
		r.s.once(t.Context())

		r.flushErr = nil
		r.s.once(t.Context())
		r.s.once(t.Context())

		if got := r.said(); got != "mark" || r.flushes != first+2 {
			t.Errorf("a record whose flush failed was written %q and flushed %d times; want written once, and "+
				"flushed until it is durable, twice", got, r.flushes-first)
		}

		if r.mark.BeganAt != began {
			t.Errorf("the rebuilt record says its stop began %q; the ledger says %q", r.mark.BeganAt, began)
		}
	})

	// A RECORD OF ANOTHER STOP THAN THE LEDGER'S, FOUND AT A START, IS HELD UNCHANGED (#2329): a
	// ledger recovered from before a later stop records the earlier one, even one that never asked EC2,
	// and the record may be the only word of the later stop, which may land yet.
	t.Run("a later stop's record beside a recovered earlier stop is held", func(t *testing.T) {
		t.Parallel()

		// THE EARLIER STOP ON ANOTHER BOOT, OR ON THIS ONE: one that never asked EC2 left the host
		// running, so the later stop is as often on the same boot, and its record names the
		// ledger's boot and instance.
		for _, earlier := range []string{"boot-0", "boot-1"} {
			r := newStopRig(t)
			r.s.judge, r.s.mayStop = nil, false
			r.boot = "boot-1"
			r.s.started = r.now
			r.record = &alloc.IdleStop{Phase: alloc.IdleStopCordoned, Node: "host", CordonedAt: "c", BeganAt: "c",
				BootID: earlier, Instance: "i-0123456789abcdef0", Schedule: "dev-wake-0"}
			r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}
			later := idlestopmark.New("boot-1", "i-0123456789abcdef0", r.now)
			r.marked, r.mark = true, later

			r.s.once(t.Context())

			if !r.marked || r.mark != later || r.record == nil {
				t.Fatalf("earlier stop on %s: a later stop's record found at a start was written over (%+v), "+
					"removed (%t), or the recovered stop undone (%+v): %s", earlier, r.mark, !r.marked, r.record,
					r.said())
			}

			r.now = r.now.Add(idleLandWithin)
			r.s.once(t.Context())

			if r.marked || r.record != nil {
				t.Errorf("earlier stop on %s: past a stop's landing, the recovered stop was not settled (%+v) or "+
					"the record kept (%t): %s", earlier, r.record, r.marked, r.said())
			}
		}
	})

	// A RECORD THAT COULD NOT BE READ BESIDE THE LEDGER'S STOP SETTLES NOTHING (#2329): it may be a
	// later stop's, which an undo of the ledger's would remove once a read succeeded.
	t.Run("a stop beside a record that could not be read is not undone while it may land", func(t *testing.T) {
		t.Parallel()

		r := newStopRig(t)
		r.s.judge, r.s.mayStop = nil, false
		r.s.started = r.now
		r.record = &alloc.IdleStop{Phase: alloc.IdleStopCordoned, Node: "host", CordonedAt: "c", BeganAt: "c",
			BootID: "boot-1", Instance: "i-0123456789abcdef0", Schedule: "dev-wake-0"}
		r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}
		later := idlestopmark.New("boot-1", "i-0123456789abcdef0", r.now)
		r.marked, r.mark = true, later
		r.readErr = fmt.Errorf("%w: input/output error", idlestopmark.ErrUnreadable)

		if done := r.s.once(t.Context()); done || r.record == nil || !r.marked || r.mark != later {
			t.Errorf("a stop beside a record that could not be read was settled (%t, %+v) or the record touched "+
				"(%t, %+v): %s", done, r.record, r.marked, r.mark, r.said())
		}
	})

	// PAST A LANDING THE LEDGER'S STOP IS SETTLED ALL THE SAME (#2418): a record this server can never
	// read strands no cordon, is kept, and lets no stop begin, until a read succeeds and it goes.
	t.Run("a record that cannot be read strands no cordon and begins no stop", func(t *testing.T) {
		t.Parallel()

		for _, phase := range []string{alloc.IdleStopStopAsked, alloc.IdleStopCordoned} {
			r := newStopRig(t)
			r.boot = "boot-1"
			r.s.started = r.now
			r.record = &alloc.IdleStop{Phase: phase, Node: "host", CordonedAt: "c", BeganAt: "c",
				BootID: "boot-1", Instance: "i-0123456789abcdef0", Schedule: "dev-wake-1"}
			r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}
			r.marked, r.mark = true, idlestopmark.New("boot-1", "i-0123456789abcdef0", r.now)
			r.readErr = fmt.Errorf("%w: permission denied", idlestopmark.ErrUnreadable)

			r.s.once(t.Context())

			if r.record == nil {
				t.Fatalf("%s: a stop was settled before it had the time to land: %s", phase, r.said())
			}

			r.now = r.now.Add(idleLandWithin)
			r.s.once(t.Context())

			if r.record != nil || len(r.idle.l.Cordons) != 0 || !r.marked {
				t.Fatalf("%s: a record that cannot be read stranded the stop (%+v) and its cordon (%v), or was touched (%t)",
					phase, r.record, r.idle.l.Cordons, r.marked)
			}

			if !r.s.unmarkOwed {
				t.Errorf("%s: the record's removal is not owed", phase)
			}

			r.verdict()
			r.events = nil
			r.s.once(t.Context())

			// NOTHING IS BEGUN, not begun and undone, and no removal tried.
			if r.said() != "" || r.record != nil {
				t.Errorf("%s: beside a record that cannot be read: %q, %+v", phase, r.said(), r.record)
			}

			r.readErr, r.s.mayStop = nil, false

			r.s.once(t.Context())

			if r.marked || r.s.unmarkOwed {
				t.Errorf("%s: the record was left (%t), or its removal owed (%t), once it could be read", phase,
					r.marked, r.s.unmarkOwed)
			}
		}
	})

	// ONLY THE VERY RECORD THIS PROCESS OWES IS ITS OWN (#2329): a write that never published leaves
	// another record that appears since held as any record a start finds, never written over.
	t.Run("a record owed is only the one written", func(t *testing.T) {
		t.Parallel()

		r := newStopRig(t)
		r.s.judge, r.s.mayStop = nil, false
		r.boot = "boot-1"
		r.s.started = r.now
		r.record = &alloc.IdleStop{Phase: alloc.IdleStopCordoned, Node: "host", CordonedAt: "c", BeganAt: "c",
			BootID: "boot-1", Instance: "i-0123456789abcdef0", Schedule: "dev-wake-1"}
		r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}
		r.markErr = errors.New("no space left on device")
		r.s.once(t.Context())

		r.markErr = nil
		other := idlestopmark.New("boot-0", "i-0123456789abcdef0", r.now)
		r.marked, r.mark = true, other
		r.events = nil
		r.s.once(t.Context())

		if !r.marked || r.mark != other || r.record == nil || r.said() != "" {
			t.Errorf("a record that appeared after a write that never published was written over, or removed with the stop: %+v: %s", r.mark,
				r.said())
		}
	})

	// A MISSING RECORD IS WRITTEN AGAIN INTO A VACANT NAME ALONE (#2329): what appeared since the read
	// is never replaced, and the stop is not settled on that pass.
	t.Run("a missing record is written only into a vacant name", func(t *testing.T) {
		t.Parallel()

		r := newStopRig(t)
		r.s.judge, r.s.mayStop = nil, false
		r.boot = "boot-1"
		r.s.started = r.now
		r.record = &alloc.IdleStop{Phase: alloc.IdleStopStopAsked, Node: "host", CordonedAt: "c", BeganAt: "c",
			BootID: "boot-1", Instance: "i-0123456789abcdef0", Schedule: "dev-wake-1"}
		r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}
		r.appeared = true

		if done := r.s.once(t.Context()); done || r.marked || !strings.Contains(r.said(), "mark refused") {
			t.Errorf("a missing record was written over what appeared (%t), or the stop settled (%t): %s", r.marked,
				done, r.said())
		}
	})

	// A DIRECTORY THAT TAKES NO RECORD NEVER STRANDS THE CORDON (#2329): held while a stop may land,
	// then settled without it.
	t.Run("a missing record that cannot be written is settled past a landing", func(t *testing.T) {
		t.Parallel()

		for _, phase := range []string{alloc.IdleStopStopAsked, alloc.IdleStopCordoned} {
			r := newStopRig(t)
			r.s.judge, r.s.mayStop = nil, false
			r.boot = "boot-1"
			r.s.started = r.now
			r.record = &alloc.IdleStop{Phase: phase, Node: "host", CordonedAt: "c", BeganAt: "c",
				BootID: "boot-1", Instance: "i-0123456789abcdef0", Schedule: "dev-wake-1"}
			r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}
			r.markErr = errors.New("no space left on device")

			r.s.once(t.Context())

			if r.record == nil {
				t.Fatalf("%s: the stop was settled before it had the time to land: %s", phase, r.said())
			}

			r.now = r.now.Add(idleLandWithin)
			r.s.once(t.Context())

			if r.record != nil || len(r.idle.l.Cordons) != 0 {
				t.Errorf("%s: a record that cannot be written stranded the stop (%+v) and its cordon (%v): %s", phase, r.record,
					r.idle.l.Cordons, r.said())
			}
		}
	})

	// A DIRECTORY THAT IS NO DIRECTORY BILLET KEEPS A RECORD IN never wedges the settling: nothing of
	// billet's is there to flush.
	t.Run("a directory that is a link settles", func(t *testing.T) {
		t.Parallel()

		r := newStopRig(t)
		r.s.judge, r.s.mayStop = nil, false
		r.flushErr = fmt.Errorf("%w: a link", idlestopmark.ErrNotARecord)

		if done := r.s.once(t.Context()); !done {
			t.Errorf("a record's directory that is a link wedged the settling: %s", r.log.String())
		}
	})

	// A FRESH CONTROLLER FLUSHES THE RECORD'S DIRECTORY BEFORE IT SETTLES (#2329): an earlier process's
	// write or removal whose flush failed reads as done, and its obligation died with it.
	t.Run("a fresh controller flushes before it settles", func(t *testing.T) {
		t.Parallel()

		r := newStopRig(t)
		r.s.judge, r.s.mayStop = nil, false
		r.flushErr = errors.New("input/output error")

		if done := r.s.once(t.Context()); done || r.flushes != 1 {
			t.Fatalf("a first flush that failed ended the settling (%t) after %d flushes", done, r.flushes)
		}

		r.flushErr = nil

		if done := r.s.once(t.Context()); !done || r.flushes != 2 {
			t.Fatalf("the first flush was not asked again (%d) or the settling not ended (%t)", r.flushes, done)
		}

		// A NEW PROCESS KEEPS ONLY THE HOST AND THE LEDGER: it flushes once again, though nothing it
		// reads says anything is owed.
		fresh := *r.s
		fresh.flushed, fresh.owedMark, fresh.unmarkOwed = false, nil, false
		fresh.once(t.Context())

		if r.flushes != 3 {
			t.Errorf("a new process over a record that reads as settled flushed %d times in all; want 3", r.flushes)
		}

		r.s.once(t.Context())

		if r.flushes != 3 {
			t.Errorf("a process that flushed once flushed again with nothing owed: %d in all", r.flushes)
		}
	})

	// A DIRECTORY THAT NEVER FLUSHES STRANDS NO CORDON, and begins no stop: the ledger's stop is held for
	// its landing time, then settled, and nothing new begins until a flush succeeds.
	t.Run("a directory that never flushes strands no cordon and begins no stop", func(t *testing.T) {
		t.Parallel()

		r := newStopRig(t)
		r.boot = "boot-1"
		r.s.started = r.now
		r.flushErr = errors.New("input/output error")
		r.record = &alloc.IdleStop{Phase: alloc.IdleStopCordoned, Node: "host", CordonedAt: "c", BeganAt: "c",
			BootID: "boot-1", Instance: "i-0123456789abcdef0", Schedule: "dev-wake-1"}
		r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}

		r.s.once(t.Context())

		if r.record == nil {
			t.Fatalf("a stop was settled before it had the time to land: %s", r.said())
		}

		r.now = r.now.Add(idleLandWithin)
		r.s.once(t.Context())

		if r.record != nil || len(r.idle.l.Cordons) != 0 {
			t.Fatalf("a directory that never flushes stranded the stop (%+v) and its cordon (%v)", r.record,
				r.idle.l.Cordons)
		}

		idle := newStopRig(t)
		idle.verdict()
		idle.flushErr = errors.New("input/output error")
		idle.s.once(t.Context())

		if got := idle.said(); got != "" || idle.record != nil {
			t.Errorf("a stop began over a directory never flushed: %q, %+v", got, idle.record)
		}
	})

	// A STOP PUBLISHES ITS RECORD ONLY INTO A VACANT NAME: something put there after it read the name
	// is never written over, and the stop begins nothing.
	t.Run("a stop's record never replaces what appeared at its name", func(t *testing.T) {
		t.Parallel()

		r := newStopRig(t)
		r.verdict()
		r.appeared = true
		r.s.once(t.Context())

		if got := r.said(); !strings.Contains(got, "mark refused") || r.marked || r.record != nil {
			t.Errorf("a stop wrote over what appeared at its record's name (%t) or began (%+v): %s", r.marked,
				r.record, got)
		}
	})

	// A CONTROLLER THAT KEEPS NO RECORD NEVER SAYS IT REMOVED ONE: a converge waits on the packaged
	// directory's record, which it does not touch.
	t.Run("a controller keeping no record says so", func(t *testing.T) {
		t.Parallel()

		r := newStopRig(t)
		r.s.judge, r.s.mayStop = nil, false
		r.s.marks = noMarks{}
		r.record = &alloc.IdleStop{Phase: alloc.IdleStopCordoned, Node: "host", CordonedAt: "c", BeganAt: "c",
			BootID: "boot-1", Instance: "i-0123456789abcdef0", Schedule: "dev-wake-1"}
		r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}
		r.s.once(t.Context())

		if said := r.log.String(); strings.Contains(said, "record of an idle stop is removed") ||
			!strings.Contains(said, "keeps no host record") {
			t.Errorf("a controller keeping no record said it removed one, or did not say it keeps none:\n%s", said)
		}
	})

	// A CONTROLLER OF ANOTHER IDENTITY DIRECTORY KEEPS NO RECORD: it takes no stop, and nothing at the
	// record's name there is billet's.
	t.Run("a record only in the packaged identity directory", func(t *testing.T) {
		t.Parallel()

		if _, ok := marksFor("/srv/billet/server").(noMarks); !ok {
			t.Error("a controller of another identity directory keeps a record")
		}

		// HOWEVER IT IS SPELLED, the packaged directory keeps its record where the guard reads it.
		for _, dir := range []string{idlestopmark.ServerDir, idlestopmark.ServerDir + "/", "/var/lib/billet//server/."} {
			if d, ok := marksFor(dir).(dirMarks); !ok || d.dir != idlestopmark.Dir || d.root != "/" {
				t.Errorf("the packaged identity directory spelled %q keeps its record at %+v", dir, marksFor(dir))
			}
		}
	})
}

// AN EARLIER STOP IS SETTLED AT A START, BY WHAT IT DID (#2256 part B2): one that never asked EC2 is
// undone whole, its wake deleted in the group it was written in; one EC2 was asked for, or may have
// been, holds its cordon while it may land, then lifts it and keeps its wake; and one the start
// cannot read, or a boot it cannot read, holds everything. A record the start finds holds every one
// of them for a stop's landing time whatever its phase (#2329), since a recovered ledger's stop may
// stand beside a later stop's record. Nothing is judged while one is recorded.
func TestAnEarlierStopIsSettledByWhatItDid(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		phase, boot string
		upFor       time.Duration
		want        string
		kept        bool
		// instance is the instance the record names, "" for this host's.
		instance string
	}{
		// A BOOT CHANGE PROVES NOTHING OF A STOP EC2 WAS ASKED FOR, which may land yet: held for
		// its landing time, its cordon and its host record with it (#2329), then ended.
		"asked, then booted again":            {alloc.IdleStopStopAsked, "boot-2", time.Minute, "", true, ""},
		"written, then booted again":          {alloc.IdleStopWakeWritten, "boot-2", time.Minute, "", true, ""},
		"asked, then booted again long ago":   {alloc.IdleStopStopAsked, "boot-2", idleLandWithin, "end, unmark", false, ""},
		"written, then booted again long ago": {alloc.IdleStopWakeWritten, "boot-2", idleLandWithin, "end, unmark", false, ""},
		"cordoned on this boot":               {alloc.IdleStopCordoned, "boot-1", time.Minute, "", true, ""},
		"cordoned on this boot, long ago": {alloc.IdleStopCordoned, "boot-1", idleLandWithin, "get, delete, end, unmark",
			false, ""},
		"wake written on this boot": {alloc.IdleStopWakeWritten, "boot-1", time.Minute, "", true, ""},
		"wake written on this boot, long ago": {alloc.IdleStopWakeWritten, "boot-1", idleLandWithin, "end, unmark", false,
			""},
		"asked, may land yet": {alloc.IdleStopStopAsked, "boot-1", time.Minute, "", true, ""},
		"asked, did not land": {alloc.IdleStopStopAsked, "boot-1", idleLandWithin, "end, unmark", false, ""},
		// A RECORD WRITTEN BEFORE ITS ASK may have come with a restored or recovered ledger, whose
		// archive was taken there, so it says nothing of whether EC2 was asked: its wake is kept
		// whatever instance it names. Only a stop recorded before its wake was keeps none.
		"cordoned, then booted again": {alloc.IdleStopCordoned, "boot-2", time.Minute, "", true, ""},
		"cordoned, then booted again long ago": {alloc.IdleStopCordoned, "boot-2", idleLandWithin,
			"get, delete, end, unmark", false, ""},
		"written, restored on another instance": {alloc.IdleStopWakeWritten, "boot-2", idleLandWithin, "end, unmark",
			false, "i-0fedcba9876543210"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newStopRig(t)
			r.boot = c.boot
			r.s.started = r.now.Add(-c.upFor)
			instance := "i-0123456789abcdef0"
			if c.instance != "" {
				instance = c.instance
			}

			r.record = &alloc.IdleStop{
				Phase: c.phase, Node: "host", CordonedAt: "cordon", Schedule: "dev-wake-1", Group: "old-group",
				WakeAt: r.now.Add(time.Hour), Instance: instance, BootID: "boot-1", BeganAt: "cordon",
			}
			wake := r.s.wakeOf(*r.record)
			r.schedule = &wake
			r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "cordon", Actor: alloc.IdleStopActor}}
			r.markOf(*r.record)

			r.s.once(t.Context())

			if got := r.said(); got != c.want {
				t.Fatalf("settling did %q, want %q\n%s", got, c.want, r.log.String())
			}

			if r.idle.reads != 0 {
				t.Errorf("the judge read its ledger %d times while a stop was recorded", r.idle.reads)
			}

			if (r.record != nil) != c.kept || (len(r.idle.l.Cordons) == 1) != c.kept {
				t.Errorf("the record %+v and cordons %v after settling; kept %t", r.record, r.idle.l.Cordons, c.kept)
			}

			if deleted := strings.Contains(c.want, "delete"); (r.schedule == nil) != deleted ||
				(deleted && !slices.Equal(r.deleted, []string{"old-group/dev-wake-1"})) {
				t.Errorf("the wake after settling is %v, deleted as %v; deleted %t in its own group", r.schedule,
					r.deleted, deleted)
			}
		})
	}

	for name, change := range map[string]func(r *stopRig){
		"an unreadable record": func(r *stopRig) { r.s.ledger = unreadableStops{r} },
	} {
		r := newStopRig(t)
		r.record = &alloc.IdleStop{Phase: alloc.IdleStopCordoned, Node: "host", CordonedAt: "c", BeganAt: "c",
			BootID: "boot-0", Schedule: "dev-wake-1"}
		r.markOf(*r.record)
		change(r)
		r.s.once(t.Context())

		if r.said() != "" || r.record == nil || r.idle.reads != 0 {
			t.Errorf("%s did %q, read the judge's ledger %d times and left the record %+v; want everything held",
				name, r.said(), r.idle.reads, r.record)
		}
	}
}

// A HOST ITS WAKE STARTED TAKES WORK AT ONCE (#2256): EC2 starts only an instance that has stopped, so a
// start later than the one the host's record names proves the stop landed, and its cordon goes on the first
// pass. Every lesser fact holds it for its landing time, a reboot of the guest's own among them, and past
// that it is lifted as ever.
func TestAStartAfterTheStopSettlesItAtOnce(t *testing.T) {
	t.Parallel()

	const (
		host  = "i-0123456789abcdef0"
		other = "i-0fedcba9876543210"
	)

	before := idleNow.Add(-time.Hour)
	// THE HOST'S CLOCK DECIDES NOTHING: the stop is recorded as begun after the start that proves it.
	began := idleNow.Add(time.Hour)
	mark := idlestopmark.New("boot-1", host, began)

	for name, c := range map[string]struct {
		mark    idlestopmark.Mark
		change  func(r *stopRig)
		started time.Time
		on      string
		err     error
		settled bool
	}{
		"started again":                              {mark: mark.WithStart(before), started: before.Add(time.Second), on: host, settled: true},
		"rebooted, never stopped":                    {mark: mark.WithStart(before), started: before, on: host},
		"an earlier start":                           {mark: mark.WithStart(before), started: before.Add(-time.Second), on: host},
		"a record naming no start, as a rebuilt one": {mark: mark, started: idleNow, on: host},
		"another instance":                           {mark: mark.WithStart(before), started: idleNow, on: other},
		"a start that cannot be read": {mark: mark.WithStart(before), started: idleNow, on: host,
			err: errors.New("no metadata service")},
		"a record of another stop's boot": {mark: idlestopmark.New("boot-0", host, began).WithStart(before),
			started: idleNow, on: host},
		"a ledger's stop of another instance": {mark: mark.WithStart(before), started: idleNow, on: host,
			change: func(r *stopRig) { r.record.Instance = other }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newStopRig(t)
			r.boot = "boot-2"
			r.s.started = r.now
			r.record = &alloc.IdleStop{
				Phase: alloc.IdleStopStopAsked, Node: "host", CordonedAt: "cordon", Schedule: "dev-wake-1",
				WakeAt: r.now.Add(time.Hour), Instance: host, BootID: "boot-1", BeganAt: began.Format(time.RFC3339Nano),
			}

			if c.change != nil {
				c.change(r)
			}

			wake := r.s.wakeOf(*r.record)
			r.schedule = &wake
			r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "cordon", Actor: alloc.IdleStopActor}}
			r.marked, r.mark = true, c.mark
			r.s.instanceStarted = func(context.Context) (string, time.Time, error) { return c.on, c.started, c.err }

			r.s.once(t.Context())

			want := ""
			if c.settled {
				want = "end, unmark"
			}

			if r.said() != want || (len(r.idle.l.Cordons) == 0) != c.settled || r.schedule == nil {
				t.Errorf("settling did %q, left cordons %v and the wake %v; want %q, the cordon lifted %t and the "+
					"wake kept\n%s", r.said(), r.idle.l.Cordons, r.schedule, want, c.settled, r.log.String())
			}

			if c.settled {
				return
			}

			// A STOP EC2 TOOK THAT NEVER CAME is lifted once its time to land is past, its wake kept.
			r.now = r.s.started.Add(idleLandWithin)
			r.s.once(t.Context())

			if r.said() != "end, unmark" || len(r.idle.l.Cordons) != 0 || r.schedule == nil {
				t.Errorf("past its landing, settling did %q and left cordons %v and the wake %v", r.said(),
					r.idle.l.Cordons, r.schedule)
			}
		})
	}
}

// A RECORD REBUILT FROM THE LEDGER PROVES NOTHING: it names no start, so a later pass that reads it back
// holds the stop as the first did.
func TestARebuiltRecordHoldsItsStop(t *testing.T) {
	t.Parallel()

	for _, phase := range []string{alloc.IdleStopCordoned, alloc.IdleStopWakeWritten, alloc.IdleStopStopAsked} {
		r := newStopRig(t)
		r.boot = "boot-2"
		r.s.started = r.now
		r.record = &alloc.IdleStop{
			Phase: phase, Node: "host", CordonedAt: "cordon", Schedule: "dev-wake-1",
			WakeAt: r.now.Add(time.Hour), Instance: "i-0123456789abcdef0", BootID: "boot-1",
			BeganAt: r.now.Add(-time.Hour).Format(time.RFC3339Nano),
		}
		r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "cordon", Actor: alloc.IdleStopActor}}
		r.s.instanceStarted = func(context.Context) (string, time.Time, error) {
			return "i-0123456789abcdef0", r.now, nil
		}

		wake := r.s.wakeOf(*r.record)
		r.schedule = &wake

		for pass := range 3 {
			r.s.once(t.Context())

			// THIS BOOT'S, not the ledger's: the converge guard refuses beside a record of this boot however
			// long its host has been up, and takes an earlier one's for spent (#2536).
			if !r.mark.Names("boot-2", "i-0123456789abcdef0") {
				t.Errorf("%s, pass %d: the rebuilt record is %+v, want one of this boot", phase, pass, r.mark)
			}

			if !r.marked || r.mark.EC2StartedAt != "" || len(r.idle.l.Cordons) != 1 || r.schedule == nil {
				t.Errorf("%s, pass %d: the record %+v (there %t), cordons %v and wake %v; want a record naming no "+
					"start, the cordon held and the wake kept", phase, pass, r.mark, r.marked, r.idle.l.Cordons, r.schedule)
			}
		}
	}
}

// A STOP'S RECORD NAMES WHEN EC2 LAST STARTED THE HOST, and one that cannot be read keeps no host up.
func TestAStopRecordsWhenItsHostWasStarted(t *testing.T) {
	t.Parallel()

	started := idleNow.Add(-24 * time.Hour)

	for name, c := range map[string]struct {
		on   string
		err  error
		want string
	}{
		"read":             {"i-0123456789abcdef0", nil, started.UTC().Format(time.RFC3339Nano)},
		"unread":           {"i-0123456789abcdef0", errors.New("no metadata service"), ""},
		"another instance": {"i-0fedcba9876543210", nil, ""},
	} {
		r := newStopRig(t)
		r.s.instanceStarted = func(context.Context) (string, time.Time, error) {
			return c.on, started, c.err
		}
		r.s.once(t.Context())

		if !r.marked || r.mark.EC2StartedAt != c.want || r.stoppedAt.IsZero() {
			t.Errorf("%s: the stop did %q and left the record %+v; want it to name %q", name, r.said(), r.mark, c.want)
		}
	}
}

// A RECORD REBUILT WHERE THIS BOOT CANNOT BE READ names the ledger's, and says so: a converge waits
// beside it until its host has been up a landing, where beside no record it would not wait at all.
func TestARecordRebuiltOnAnUnreadBootNamesTheLedgers(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	r.s.started = r.now
	r.s.bootID = func() (string, error) { return "", errors.New("no /proc") }
	r.record = &alloc.IdleStop{Phase: alloc.IdleStopStopAsked, Node: "host", CordonedAt: "c", BeganAt: "c",
		BootID: "boot-0", Instance: "i-0123456789abcdef0", Schedule: "dev-wake-1"}
	r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}

	r.s.once(t.Context())

	if !r.marked || !r.mark.Names("boot-0", "i-0123456789abcdef0") || len(r.idle.l.Cordons) != 1 ||
		!strings.Contains(r.log.String(), "this boot's id could not be read") {
		t.Errorf("the rebuilt record is %+v (there %t), cordons %v; want the ledger's boot, the cordon held, said:\n%s",
			r.mark, r.marked, r.idle.l.Cordons, r.log.String())
	}
}

// A BOOT THAT CANNOT BE READ ONLY GOES UNSAID (#2329): what settles a stop is its time to land, so its
// cordon is held until then and lifted after, whether or not this boot's id reads.
func TestAnUnreadableBootStrandsNoCordon(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	r.s.judge, r.s.mayStop = nil, false
	r.s.started = r.now
	r.s.bootID = func() (string, error) { return "", errors.New("no /proc") }
	r.record = &alloc.IdleStop{Phase: alloc.IdleStopStopAsked, Node: "host", CordonedAt: "c", BeganAt: "c",
		BootID: "boot-0", Schedule: "dev-wake-1"}
	r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}
	r.markOf(*r.record)

	r.s.once(t.Context())

	if r.said() != "" || r.record == nil {
		t.Fatalf("a stop that may yet land was settled: %q", r.said())
	}

	r.now = r.now.Add(idleLandWithin)
	r.s.once(t.Context())

	if r.said() != "end, unmark" || r.record != nil || !strings.Contains(r.log.String(), "this boot's id could not be read") {
		t.Errorf("past its landing the stop did %q, leaving %+v; want settled, the boot said unread:\n%s", r.said(),
			r.record, r.log.String())
	}
}

// unreadableStops is a ledger whose record cannot be read.
type unreadableStops struct{ *stopRig }

func (unreadableStops) RecordedIdleStop(context.Context) (alloc.IdleStop, bool, error) {
	return alloc.IdleStop{}, false, fmt.Errorf("%w: a wake of no time", alloc.ErrIdleUnreadable)
}

// A CONTROLLER THAT NO LONGER STOPS STILL SETTLES (#2256 part B2): one whose configuration names
// no idle stop at all settles what an earlier one recorded, then is done; with nothing recorded
// it is done at once and reads nothing else.
func TestAControllerThatNoLongerStopsStillSettles(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	r.s.judge, r.s.mayStop = nil, false
	r.boot = "boot-2"
	r.record = &alloc.IdleStop{Phase: alloc.IdleStopStopAsked, Node: "host", CordonedAt: "c", BeganAt: "c",
		BootID: "boot-1", Schedule: "dev-wake-1", Group: "old-group"}
	r.schedule = &awsscheduler.Wake{Name: "dev-wake-1", Group: "old-group"}
	r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}
	r.markOf(*r.record)

	if done := r.s.once(t.Context()); done {
		t.Fatal("a stopper was done on the pass that settled a stop")
	}

	if r.said() != "end, unmark" || r.marked || r.record != nil || len(r.idle.l.Cordons) != 0 || r.schedule == nil {
		t.Fatalf("settling did %q, leaving %+v, %v and %v; want its cordon lifted and its wake kept", r.said(),
			r.record, r.idle.l.Cordons, r.schedule)
	}

	if done := r.s.once(t.Context()); !done {
		t.Error("a stopper with nothing recorded and no judge was not done")
	}
}

// AN UNDO'S PARTS EACH HAVE THEIR OWN BOUND: a wake's delete that uses all of its own leaves the
// ledger's end its whole bound, so a Scheduler that hangs never strands the stop's cordon.
func TestAnUndosPartsEachHaveTheirOwnBound(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newStopRig(t)
		r.s.wake = hangingDelete{r}
		st := alloc.IdleStop{Phase: alloc.IdleStopCordoned, Node: "host", CordonedAt: "c", BeganAt: "c",
			Schedule: "dev-wake-1"}
		r.record = &st
		r.idle.l.Cordons = []alloc.IdleCordon{{Node: "host", CordonedAt: "c", Actor: alloc.IdleStopActor}}

		r.s.undo(t.Context(), st, true, "a test")

		if r.record != nil || len(r.idle.l.Cordons) != 0 {
			t.Errorf("after a delete that used its whole bound, the record is %+v and the cordons %v",
				r.record, r.idle.l.Cordons)
		}
	})
}

// hangingDelete is the rig's Scheduler, its delete answering only once its context ends.
type hangingDelete struct{ *stopRig }

func (hangingDelete) Delete(ctx context.Context, _, _ string) error {
	<-ctx.Done()

	return ctx.Err()
}

// THE STOP'S OWN CORDON ALONE IS SET ASIDE, AND MUST STAND: the judge, given the stop, reads no
// operator in its own cordon, and reads one in a cordon of another time, actor or host, and
// where its own was lifted.
func TestOnlyTheStopsOwnCordonIsSetAside(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	own := alloc.IdleStop{Node: "host", CordonedAt: "mine"}
	mine := alloc.IdleCordon{Node: "host", CordonedAt: "mine", Actor: alloc.IdleStopActor}

	for name, c := range map[string]struct {
		cordons  []alloc.IdleCordon
		operator bool
	}{
		"its own":           {[]alloc.IdleCordon{mine}, false},
		"another time":      {[]alloc.IdleCordon{{Node: "host", CordonedAt: "theirs", Actor: alloc.IdleStopActor}}, true},
		"another actor":     {[]alloc.IdleCordon{{Node: "host", CordonedAt: "mine", Actor: "operator"}}, true},
		"another host":      {[]alloc.IdleCordon{{Node: "other", CordonedAt: "mine", Actor: alloc.IdleStopActor}}, true},
		"its own and other": {[]alloc.IdleCordon{mine, {Node: "x", CordonedAt: "y", Actor: "operator"}}, true},
		"its own lifted":    {nil, true},
	} {
		r.idle.l.Cordons = c.cordons
		if f := r.s.judge.facts(t.Context(), &own); f.Operator != c.operator {
			t.Errorf("%s: operator %t, want %t", name, f.Operator, c.operator)
		}

		if f := r.s.judge.facts(t.Context(), nil); f.Operator != (len(c.cordons) != 0) {
			t.Errorf("%s with no stop under way reads operator %t", name, f.Operator)
		}
	}
}

// laggingPlane is the rig's plane, each read of it taking two thirds of an observation's bound.
type laggingPlane struct {
	fakePlane
	r *stopRig
}

func (l laggingPlane) ContactOf(name string) (nodeplane.Contact, bool) {
	l.r.advance(2 * idleObserveWithin / 3)

	return l.fakePlane.ContactOf(name)
}

// A STOP THAT DID NOT SEE ITSELF THROUGH HOLDS OFF THE NEXT, longer each time up to its bound,
// so a Scheduler or an EC2 that keeps failing cordons the node now and then, never back to back.
func TestAStopThatFailedHoldsOffTheNext(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	r.getErr = awsscheduler.ErrNotFound

	begun := func() int { return strings.Count(r.said(), "begin") }

	r.s.once(t.Context())

	if begun() != 1 {
		t.Fatalf("the first stop did %s", r.said())
	}

	// THE DEPLOYMENT STAYS IDLE between the attempts: its node's last report of what it runs a
	// minute old, its last request an hour gone.
	quiet := func() {
		r.idle.l.Nodes[0].InventoryAt = r.now.Add(-time.Minute)
		r.edge.last = r.now.Add(-time.Hour)
	}

	for _, wait := range []time.Duration{idleRetryAfter, 2 * idleRetryAfter, 4 * idleRetryAfter} {
		r.advance(wait - time.Second)
		quiet()
		r.s.once(t.Context())

		before := begun()

		r.advance(time.Second)
		quiet()
		r.s.once(t.Context())

		if begun() != before+1 {
			t.Fatalf("after a wait of %s the next stop did not begin, or one began before it: %s", wait, r.said())
		}
	}

	if got := strings.Count(r.said(), "create"); got != 4 {
		t.Errorf("four stops wrote %d wakes", got)
	}
}

// A WAKE IS RECORDED AT SCHEDULER'S OWN PRECISION, a whole second, so the lead the stop measures
// is the schedule's own.
func TestAWakeIsRecordedToTheSecond(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	r.idle.l.NextWebhook = idleNow.Add(time.Hour + 700*time.Millisecond)
	r.verdict()
	r.s.once(t.Context())

	if r.record == nil || !r.record.WakeAt.Equal(idleNow.Add(55*time.Minute)) ||
		!r.written[0].At.Equal(r.record.WakeAt) {
		t.Fatalf("the wake recorded is %+v and written %+v, want %s", r.record, r.written, idleNow.Add(55*time.Minute))
	}
}

// flippingPlane is the rig's plane, giving its word as the rig's for good reads, then as flip
// changes it, its last answer still standing.
type flippingPlane struct {
	fakePlane
	good  int
	reads int
	flip  func(*nodeplane.Contact)
}

func (f *flippingPlane) ContactOf(name string) (nodeplane.Contact, bool) {
	c, held := f.fakePlane.ContactOf(name)

	f.reads++
	if f.reads > f.good {
		f.flip(&c)
	}

	return c, held
}

// THE CLAIM'S READ HOLDS THE NODE AS THE JUDGE PROVED IT (#2256): a registration begun or moved,
// an instance it runs, or another node beside it, between the judge's read and the claim's a
// moment later, ends the stop, its last answer still standing.
func TestTheClaimsReadHoldsTheNodeAsProved(t *testing.T) {
	t.Parallel()

	for name, flip := range map[string]func(*nodeplane.Contact){
		"a registration begun":   func(c *nodeplane.Contact) { c.InContact = false },
		"a registration moved":   func(c *nodeplane.Contact) { c.Epoch++ },
		"an instance it runs":    func(c *nodeplane.Contact) { c.RunsNothing = false },
		"another node beside it": func(c *nodeplane.Contact) { c.Alone = false },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newStopRig(t)
			r.verdict()
			r.onAdvance = func(to string) {
				if to == alloc.IdleStopWakeWritten {
					r.s.judge.plane = &flippingPlane{
						// ASKED, ANSWERED AND THE JUDGE'S READ, then the claim's.
						fakePlane: r.plane, good: 3, flip: flip,
					}
				}
			}
			r.s.once(t.Context())

			if got, want := r.said(), "exclusion, mark, begin, create, get, advance wake_written, get, delete, end, unmark, release"; got != want {
				t.Fatalf("the stop did\n  %s\nwant\n  %s\n%s", got, want, r.log.String())
			}

			r.undoneFor("the node's claim read since the cordon is no longer the one the plane keeps")
		})
	}
}

// THE CLAIM'S WAIT KEEPS TO ITS BOUND: a node that never reports holds the stop's cordon no longer
// than the wait promises, its last sleep cut to what is left.
func TestTheClaimsWaitKeepsToItsBound(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	r.verdict()
	r.claimReport = false
	r.s.once(t.Context())

	var waited time.Duration
	for _, d := range r.slept {
		waited += d
	}

	if waited != idleClaimWithin {
		t.Errorf("the stop waited %s for a claim, want exactly its bound %s", waited, idleClaimWithin)
	}

	r.undoneFor("the node reported no upgrade claim it read since it was asked")
}

// ONLY THE ANSWER TO THIS PROOF'S QUESTION OF THIS STOP PROVES ANYTHING (#2346): one that answers an
// earlier question, or another stop's, is no proof, and the stop asks EC2 nothing.
func TestOnlyThisProofsAnswerIsProof(t *testing.T) {
	t.Parallel()

	for name, answer := range map[string]func(c *nodeplane.Contact){
		"another question": func(c *nodeplane.Contact) { c.ClaimAnswered = "question-0" },
		"another stop":     func(c *nodeplane.Contact) { c.ClaimStop = "an earlier stop" },
	} {
		r := newStopRig(t)
		r.verdict()
		r.claimReport = false
		r.onSleep = func(time.Duration) {
			c := r.plane["host"]
			c.ClaimAnswered = r.plane["host"+askedOf].ClaimAnswered
			answer(&c)
			r.plane["host"] = c
		}
		r.s.once(t.Context())

		if strings.Contains(r.said(), "create") {
			t.Errorf("%s: its answer was taken for proof: %s", name, r.said())
		}

		r.undoneFor("the node reported no upgrade claim it read since it was asked")
	}
}

// readsAsAConverge is an EC2 that, as it is asked, reads the host's record as a converge does once
// its guard is published.
type readsAsAConverge struct {
	*stopRig
	dir   string
	found []bool
}

func (e *readsAsAConverge) Stop(ctx context.Context, instance string) (string, error) {
	_, found, err := idlestopmark.Read(e.dir)
	if err != nil {
		return "", err
	}

	e.found = append(e.found, found)

	return e.stopRig.Stop(ctx, instance)
}

// A CONVERGE THAT TAKES THE GUARD AFTER THE NODE ANSWERED IS KEPT OUT BY THE HOST'S RECORD (#2346,
// #2329): the answer proves the guard was free when it was read, never that it is when EC2 is asked, so
// the record is there by then for the converge to read once its claim is published.
func TestAConvergeAfterTheAnswerFindsTheRecord(t *testing.T) {
	t.Parallel()

	r := newStopRig(t)
	r.verdict()

	ec2 := &readsAsAConverge{stopRig: r, dir: t.TempDir()}
	r.s.ec2, r.s.marks = ec2, dirMarks{dir: ec2.dir, root: ec2.dir}
	r.boot = "8b1e2c4a-3f5d-4e6b-9a7c-0d1e2f3a4b5c"
	r.s.once(t.Context())

	if len(ec2.found) == 0 || slices.Contains(ec2.found, false) {
		t.Errorf("a converge that took its guard after the answer found the host's record %v as EC2 was asked, "+
			"want it each time: %s\n%s", ec2.found, r.said(), r.log.String())
	}
}

// slowEdge is the rig's edge, its reads after the quick ones taking past an observation's bound.
type slowEdge struct {
	*mutableActivity
	r     *stopRig
	quick int
	reads int
}

func (e *slowEdge) Activity() (int, time.Time) {
	e.reads++
	if e.reads > e.quick {
		e.r.advance(idleObserveWithin + time.Second)
	}

	return e.mutableActivity.Activity()
}

// rigMarks is the rig's host record of a stop, which says what it does in the rig's events: a
// write "mark", a removal of one there "unmark", a removal of none nothing.
type rigMarks stopRig

func (m *rigMarks) Write(mark idlestopmark.Mark) error {
	r := (*stopRig)(m)

	if r.marked || r.appeared {
		r.events = append(r.events, "mark refused")

		return fs.ErrExist
	}

	r.events = append(r.events, "mark")

	if r.markErr != nil {
		return r.markErr
	}

	r.marked, r.mark = true, mark

	if r.landedErr != nil {
		err := r.landedErr
		r.landedErr = nil

		return err
	}

	return nil
}

func (m *rigMarks) Flush() error {
	r := (*stopRig)(m)
	r.flushes++

	return r.flushErr
}

func (m *rigMarks) Remove() error {
	r := (*stopRig)(m)
	r.removes++

	if r.unlinkedErr != nil {
		err := r.unlinkedErr
		r.unlinkedErr, r.marked = nil, false

		return err
	}

	if !r.marked {
		return nil
	}

	if r.removeErr != nil {
		err := r.removeErr
		r.removeErr = nil

		return err
	}

	r.events = append(r.events, "unmark")
	r.unmarkedAt = r.now
	r.marked = false

	return nil
}

func (m *rigMarks) Read() (idlestopmark.Mark, bool, error) {
	if m.readErr != nil {
		return idlestopmark.Mark{}, false, m.readErr
	}

	return m.mark, m.marked, nil
}

// markOf is the rig's record of the stop st, as a controller that wrote it would have.
func (r *stopRig) markOf(st alloc.IdleStop) {
	r.marked, r.mark = true, idlestopmark.New(st.BootID, st.Instance, r.now)
}

// A BOOT ID THE KERNEL WOULD NOT WRITE IS UNREAD, so no record is named by one: writing that record is
// refused, and beside none a converge does not wait.
func TestOnlyABootIDIsRead(t *testing.T) {
	t.Parallel()

	const boot = "3f2b8c1e-5a4d-4e6f-9b7a-0c1d2e3f4a5b"

	for name, c := range map[string]struct {
		holds string
		want  string
	}{
		"a boot id":       {boot + "\n", boot},
		"nothing":         {"\n", ""},
		"not a boot id":   {"not-a-boot-id\n", ""},
		"a truncated one": {boot[:20] + "\n", ""},
	} {
		path := filepath.Join(t.TempDir(), "boot_id")
		if err := os.WriteFile(path, []byte(c.holds), 0o600); err != nil {
			t.Fatal(err)
		}

		if got, err := bootIDAt(path); got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%s reads as %q, %v; want %q", name, got, err, c.want)
		}
	}

	if got, err := bootIDAt(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Errorf("a missing file reads as %q", got)
	}
}
