package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/awsinstance"
	"github.com/billet-dev/billet/internal/awsscheduler"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/idlestop"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// The idle stop's bounds (#2256).
const (
	// idleClaimMargin is how long after its cordon a node's claim report must arrive to count:
	// the root node reads the converge guard a moment before it reports, so one that arrives at
	// the cordon's instant may describe the host before it.
	idleClaimMargin = 5 * time.Second
	// idleClaimWithin is how long a stop waits for that report, two of the node's intervals and
	// some: a node that has not reported by then is not one the stop can read.
	idleClaimWithin = 2*nodeapi.UpgradeClaimEvery + 30*time.Second
	// idleClaimPoll is how often the stop looks for it.
	idleClaimPoll = 2 * time.Second
	// idleLandWithin is how long after EC2 accepted a stop the controller waits to be ended by
	// its host's shutdown: a stop took 15.8 to 19.3 s (measured 2026-12-19), and one still
	// running past this did not land.
	idleLandWithin = 3 * time.Minute
	// idleStopAsks is how many times an answer that is neither EC2's acceptance nor its refusal
	// asks again: a repeat stop of an instance stopping or stopped takes nothing more.
	idleStopAsks = 3
	// idleUndoWithin bounds an undo begun on a context that ended.
	idleUndoWithin = 30 * time.Second
	// idleWakeAge is how long Scheduler keeps retrying a wake whose start failed.
	idleWakeAge = time.Hour
)

// idleStopLedger is what the stop writes and reads of its own record.
type idleStopLedger interface {
	BeginIdleStop(ctx context.Context, plan alloc.IdleStopPlan) (alloc.IdleStop, error)
	AdvanceIdleStop(ctx context.Context, s alloc.IdleStop, to string) (alloc.IdleStop, error)
	EndIdleStop(ctx context.Context, s alloc.IdleStop) (bool, error)
	RecordedIdleStop(ctx context.Context) (alloc.IdleStop, bool, error)
}

// wakeScheduler writes, reads and deletes one-time wakes (awsscheduler).
type wakeScheduler interface {
	Create(ctx context.Context, w awsscheduler.Wake) (string, error)
	Get(ctx context.Context, name, group string) (awsscheduler.Schedule, error)
	Delete(ctx context.Context, name, group string) error
}

// instanceStopper stops this host's instance (awsinstance).
type instanceStopper interface {
	Stop(ctx context.Context, instance string) (string, error)
}

// idleStopper stops its host once its judge proves the deployment idle (#2256 part B2), and
// settles what an earlier stop left. Only the controller runs it.
//
// THE ORDER IS THE SAFETY. The host authority's exclusion first, so no operator command that
// holds it is under way and none takes it until the stop is asked; then the intent and its own
// cordon, one transaction, so a later start undoes exactly that; then a claim report of the node
// received after the cordon, and every condition proved again with that cordon alone set aside;
// then the wake, written and read back; and the edge read last, immediately before EC2 is
// asked. Anything that fails before EC2 accepted the stop is undone whole; once EC2 may have
// accepted it, the wake is never deleted, since a stop that lands without it never wakes.
type idleStopper struct {
	judge  *idleJudge
	ledger idleStopLedger
	// exclusion takes the host authority's exclusion without waiting, answering its release.
	exclusion func(ctx context.Context) (func() error, error)
	wake      wakeScheduler
	ec2       instanceStopper
	cfg       config.IdleStopWakeConfig
	// instance answers this host's EC2 instance id.
	instance func(ctx context.Context) (string, error)
	// bootID answers this boot's id.
	bootID func() (string, error)
	// sleep waits d or until ctx ends, answering ctx's error then.
	sleep func(ctx context.Context, d time.Duration) error
	log   *slog.Logger
}

// run settles and judges every idleEvery until ctx ends.
func (s *idleStopper) run(ctx context.Context) {
	tick := time.NewTicker(idleEvery)
	defer tick.Stop()

	for {
		s.once(ctx)

		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// once settles any stop recorded, and otherwise judges and, where the verdict says so, stops.
func (s *idleStopper) once(ctx context.Context) {
	if !s.settle(ctx) {
		return
	}

	if v := s.judge.judge(ctx); v.Stop {
		s.stop(ctx, v)
	}
}

// settle undoes a stop an earlier process, or this one, recorded and did not see through,
// answering whether none is recorded now. A stop that cannot be read is not settled.
func (s *idleStopper) settle(ctx context.Context) bool {
	st, found, err := s.ledger.RecordedIdleStop(ctx)
	if err != nil {
		s.log.Warn("the idle stop could not read the stop it recorded; the host stays up", "error", err)

		return false
	}

	if !found {
		return true
	}

	boot, err := s.bootID()
	if err != nil {
		s.log.Warn("the idle stop could not read this boot's id, so cannot tell whether its host stopped; "+
			"its cordon stays", "error", err)

		return false
	}

	switch {
	case boot != st.BootID:
		// THE HOST STOPPED AND WAS STARTED AGAIN: its wake fired or another started it, so the
		// wake is due nothing more, and its cordon is lifted.
		s.undo(ctx, st, true, "the host was started again after its idle stop")
	case st.Phase != alloc.IdleStopStopAsked:
		// THE STOP WAS NEVER ASKED of EC2: a controller ended mid-way, on this boot.
		s.undo(ctx, st, true, "an idle stop ended before it asked EC2 to stop its host")
	case s.judge.now().Sub(s.judge.started) < idleLandWithin:
		// ASKED, ON THIS BOOT, BY A CONTROLLER SINCE RESTARTED: the stop may land yet, so its
		// cordon holds until it has had the time to.
		return false
	default:
		// ASKED, AND THIS HOST STILL RUNS LONG AFTER: the stop did not land. Its wake is kept,
		// which starts a running host to no effect, since a stop that lands late still wakes.
		s.undo(ctx, st, false, "an idle stop EC2 was asked for did not stop its host")
	}

	return false
}

// stop carries out a verdict to stop.
func (s *idleStopper) stop(ctx context.Context, v idlestop.Verdict) {
	release, err := s.exclusion(ctx)
	if err != nil {
		s.log.Info("the host's authority is held, by an operator's command or a retirement; the host stays up",
			"error", err)

		return
	}

	defer func() {
		if err := release(); err != nil {
			s.log.Warn("could not release the host's authority after an idle stop", "error", err)
		}
	}()

	instance, err := s.instance(ctx)
	if err != nil {
		s.log.Warn("the idle stop could not read this host's instance id; the host stays up", "error", err)

		return
	}

	boot, err := s.bootID()
	if err != nil {
		s.log.Warn("the idle stop could not read this boot's id; the host stays up", "error", err)

		return
	}

	node := s.judge.node
	if node == "" || v.Wake.IsZero() {
		s.log.Warn("the idle stop's verdict named no node or no wake; the host stays up")

		return
	}

	since := s.judge.now()
	name := fmt.Sprintf("%s-%020d", s.cfg.Prefix, since.UnixNano())

	st, err := s.ledger.BeginIdleStop(ctx, alloc.IdleStopPlan{
		Node: node, Schedule: name, Instance: instance, BootID: boot, WakeAt: v.Wake,
	})
	if err != nil {
		s.log.Info("the idle stop could not begin; the host stays up", "error", err)

		return
	}

	s.log.Info("the deployment is idle; its host is stopping", "node", node, "wake", st.WakeAt, "schedule", name)

	if why := s.prove(ctx, st, since); why != "" {
		s.undo(ctx, st, false, why)

		return
	}

	w := awsscheduler.Wake{
		Name: name, Group: s.cfg.Group, At: st.WakeAt, Instance: instance, RoleARN: s.cfg.Role,
		DeadLetterARN: s.cfg.DeadLetter, Retries: awsscheduler.MaxRetries, MaxAge: idleWakeAge,
	}

	if why := s.writeWake(ctx, w); why != "" {
		s.undo(ctx, st, true, why)

		return
	}

	if st, err = s.ledger.AdvanceIdleStop(ctx, st, alloc.IdleStopWakeWritten); err != nil {
		s.undo(ctx, st, true, "the idle stop could not record its wake: "+err.Error())

		return
	}

	// EVERY CONDITION AGAIN, THE LEDGER FIRST AND THE EDGE LAST: what arrived while the wake was
	// written is not let through.
	if why := s.reprove(ctx, st, since); why != "" {
		s.undo(ctx, st, true, why)

		return
	}

	if st, err = s.ledger.AdvanceIdleStop(ctx, st, alloc.IdleStopStopAsked); err != nil {
		s.undo(ctx, st, true, "the idle stop could not record its ask: "+err.Error())

		return
	}

	if why := s.quiet(since); why != "" {
		s.undo(ctx, st, true, why)

		return
	}

	s.ask(ctx, st, instance)
}

// prove waits for a claim report of the node received after the stop's cordon, then proves
// every condition again: "" when it may go on, else why not.
func (s *idleStopper) prove(ctx context.Context, st alloc.IdleStop, since time.Time) string {
	cordoned, err := time.Parse(time.RFC3339Nano, st.CordonedAt)
	if err != nil {
		return "the idle stop's cordon has no time it can read"
	}

	deadline := s.judge.now().Add(idleClaimWithin)

	for {
		if why := s.quiet(since); why != "" {
			return why
		}

		if c, held := s.judge.plane.ContactOf(st.Node); held && c.ClaimAt.After(cordoned.Add(idleClaimMargin)) {
			break
		}

		if !s.judge.now().Before(deadline) {
			return "the node reported no upgrade claim after its cordon"
		}

		if err := s.sleep(ctx, idleClaimPoll); err != nil {
			return "the controller is stopping"
		}
	}

	return s.reprove(ctx, st, since)
}

// reprove judges again, with the stop's own cordon set aside, and holds the stop to a verdict
// whose wake is no later than the one recorded: "" when it may go on, else why not.
func (s *idleStopper) reprove(ctx context.Context, st alloc.IdleStop, since time.Time) string {
	v := idlestop.Judge(s.judge.facts(ctx, &st), s.judge.after)

	switch {
	case !v.Stop:
		reasons := make([]string, 0, len(v.Reasons))
		for _, r := range v.Reasons {
			reasons = append(reasons, string(r))
		}

		return fmt.Sprintf("the deployment is not idle on a second look: %v", reasons)
	case s.judge.node != st.Node:
		return "the deployment's node is not the one the stop cordoned"
	case v.Wake.Before(st.WakeAt):
		return "work came due before the wake the stop recorded"
	}

	return s.quiet(since)
}

// quiet says whether the edge served nothing since the stop began: "" when it did not.
func (s *idleStopper) quiet(since time.Time) string {
	e := s.judge.edge.load()
	if e == nil {
		return "the edge is not served"
	}

	if inFlight, last := e.Activity(); inFlight != 0 || last.After(since) {
		return "the edge served a request while the host was stopping"
	}

	return ""
}

// writeWake writes w and reads it back: "" once Scheduler answers it as written, else why not.
// Whatever the create answered, the read decides.
func (s *idleStopper) writeWake(ctx context.Context, w awsscheduler.Wake) string {
	_, cerr := s.wake.Create(ctx, w)

	got, err := s.wake.Get(ctx, w.Name, w.Group)
	if err != nil {
		return fmt.Sprintf("the wake could not be read back (its create answered %v): %v", cerr, err)
	}

	if !got.Is(w) {
		return "the wake read back is not the one written"
	}

	return ""
}

// ask asks EC2 to stop the instance, and waits to be ended by the stop.
func (s *idleStopper) ask(ctx context.Context, st alloc.IdleStop, instance string) {
	var err error

	for range idleStopAsks {
		var state string
		if state, err = s.ec2.Stop(ctx, instance); err == nil {
			s.log.Info("EC2 is stopping this host", "instance", instance, "state", state, "wake", st.WakeAt)

			break
		}

		// A REFUSAL IS PROOF NOTHING WAS DONE, and the stop is undone whole.
		if ec2Refused(err) {
			s.undo(ctx, st, true, "EC2 refused to stop this host: "+err.Error())

			return
		}

		s.log.Warn("EC2's answer to the stop is not known; asking again", "error", err)

		if serr := s.sleep(ctx, 5*time.Second); serr != nil {
			return
		}
	}

	if err != nil {
		s.log.Warn("EC2 never answered the stop; it may land yet, so its wake is kept", "error", err)
	}

	// THE HOST'S SHUTDOWN ENDS THIS PROCESS: one still running past the bound was not stopped.
	if s.sleep(ctx, idleLandWithin) != nil {
		return
	}

	s.undo(ctx, st, false, "this host still runs after EC2 was asked to stop it")
}

// ec2Refused says err is EC2's own refusal of the stop, which did nothing: a 4xx it answered, never
// a failure to answer, a throttle, or an instance in a state it would not stop from, which may be a
// stop already under way that lands without the wake a refusal deletes.
func ec2Refused(err error) bool {
	api, ok := errors.AsType[*awsinstance.APIError](err)

	return ok && api.Status >= http.StatusBadRequest && api.Status < http.StatusInternalServerError &&
		!errors.Is(err, awsinstance.ErrThrottled) && !errors.Is(err, awsinstance.ErrIncorrectState)
}

// undo lifts the stop's own cordon and forgets it, deleting its wake first where deleteWake
// says the stop never asked EC2. It runs to its end on a context that ended.
func (s *idleStopper) undo(ctx context.Context, st alloc.IdleStop, deleteWake bool, why string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), idleUndoWithin)
	defer cancel()

	s.log.Info("the idle stop is undone; the host stays up", "reason", why, "schedule", st.Schedule)

	if deleteWake {
		if err := s.wake.Delete(ctx, st.Schedule, s.cfg.Group); err != nil &&
			!errors.Is(err, awsscheduler.ErrNotFound) {
			// A WAKE LEFT BEHIND STARTS A RUNNING HOST, which does nothing; it is said and left.
			s.log.Warn("the idle stop's wake could not be deleted; it will start a running host, which does "+
				"nothing", "schedule", st.Schedule, "error", err)
		}
	}

	lifted, err := s.ledger.EndIdleStop(ctx, st)

	switch {
	case err != nil:
		s.log.Warn("the idle stop could not lift its cordon; the next pass tries again", "error", err)
	case !lifted:
		s.log.Info("the idle stop's cordon was lifted already, or replaced by an operator's, which stays",
			"node", st.Node)
	}
}
