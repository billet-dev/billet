package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/awsscheduler"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/hostauthority"
	"github.com/billet-dev/billet/internal/idlestop"
	"github.com/billet-dev/billet/internal/idlestopmark"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/wirecert"
)

// The idle stop's bounds (#2256).
const (
	// idleClaimWithin is how long a stop waits for its node to answer a question of its host's upgrade
	// claim: two of the node's ordinary intervals and some, though while it is asked the node reports
	// every nodeapi.UpgradeClaimAsked.
	idleClaimWithin = 2*nodeapi.UpgradeClaimEvery + 15*time.Second
	// idleClaimPoll is how often the stop looks for it.
	idleClaimPoll = 2 * time.Second
	// idleLandWithin is how long after EC2 was asked to stop the host the controller waits to be
	// ended by the host's shutdown, as the converge guard counts it.
	idleLandWithin = idlestopmark.LandWithin
	// idleStopAsks is how many times EC2 is asked, each after the whole proof again.
	idleStopAsks = 3
	// idleAskWithin bounds one ask of EC2, a single request.
	idleAskWithin = 15 * time.Second
	// idleBackupWithin bounds the backup a stop takes before it asks EC2: a backup that answers
	// after it undoes the stop. The bound is cooperative: the snapshot and the upload end on it,
	// a local file's hashing or sync does not, and a backup is never abandoned while it holds the
	// authority lock it borrowed.
	idleBackupWithin = 5 * time.Minute
	// idleAskApart is the pause between two asks.
	idleAskApart = 5 * time.Second
	// idleUndoWithin bounds each part of an undo: the wake's delete, and the ledger's end apart.
	idleUndoWithin = 45 * time.Second
	// idleWakeAge is how long Scheduler keeps retrying a wake whose start failed.
	idleWakeAge = time.Hour
	// idleRetryAfter is how long after a stop that did not see itself through the next may begin,
	// doubling with each that follows up to idleRetryMax, so a Scheduler or an EC2 that keeps
	// failing cordons the deployment's node only now and then, never back to back.
	idleRetryAfter = 15 * time.Minute
	idleRetryMax   = 4 * time.Hour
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

// idleStopper settles what an earlier idle stop left (#2256 part B2) and, where its
// configuration lets it, stops its host once its judge proves the deployment idle. Only the
// controller runs it.
//
// THE ORDER IS THE SAFETY. The host authority's exclusion first, so no operator command that
// holds it is under way and none takes it until the stop is asked; then the intent and its own
// cordon, one transaction, so a later start undoes exactly that; then a claim report the node
// read after the cordon, and every condition proved again with that cordon alone set aside and
// standing; then the wake, written and read back; and the whole proof again immediately before
// each ask of EC2, the edge read last. Anything that fails before EC2 was asked is undone whole;
// once EC2 was asked, whatever it answered, the wake is never deleted, since a stop that lands
// without it never wakes, and the cordon holds until the stop has had its time to land.
type idleStopper struct {
	// judge proves the deployment idle; nil where this controller only settles.
	judge *idleJudge
	// mayStop says a stop may be begun: false where the configuration names no wake, or the
	// host's authority cannot be taken, and earlier stops are only settled.
	mayStop bool
	ledger  idleStopLedger
	// exclusion takes the host authority's exclusion without waiting, answering its release and
	// the authority lock it holds.
	exclusion func(ctx context.Context) (func() error, *wirecert.AuthorityLock, error)
	// backup takes the deployment's archive under that lock and proves it held off the host
	// (#2256 part D), answering its name.
	backup func(ctx context.Context, lock *wirecert.AuthorityLock) (string, error)
	// backupWithin bounds the backup, idleBackupWithin when zero.
	backupWithin time.Duration
	// marks is the host's own record that a stop may be under way, which the converge guard reads
	// (#2329): written before the ledger records a stop, removed only once it no longer does;
	// unmarkOwed is a removal not yet proved durable.
	marks      idleMarks
	unmarkOwed bool
	// owedMark is the record this process last wrote of the stop the ledger backs, not yet proved
	// durable: a write published with its directory's flush failed reads as written, so the
	// directory is flushed again while the record reads as exactly this one. Nil when none is owed.
	owedMark *idlestopmark.Mark
	// flushed is whether this process flushed the record's directory once: an earlier one's write
	// or removal whose flush failed reads as done, so a fresh controller flushes before it settles.
	flushed bool
	wake    wakeScheduler
	ec2     instanceStopper
	cfg     config.IdleStopWakeConfig
	// instance answers this host's EC2 instance id.
	instance func(ctx context.Context) (string, error)
	// instanceStarted answers this host's EC2 instance id and when EC2 last started it.
	instanceStarted func(ctx context.Context) (string, time.Time, error)
	// bootID answers this boot's id.
	bootID func() (string, error)
	// now and started are the controller's clock and when it began to serve.
	now     func() time.Time
	started time.Time
	// sleep waits d or until ctx ends, answering ctx's error then.
	sleep func(ctx context.Context, d time.Duration) error
	log   *slog.Logger

	// tries counts the stops begun since one last saw itself through, and nextTry is when the
	// next may begin.
	tries   int
	nextTry time.Time
	// saidUnaskable is whether askable's node was said to be on too old a release.
	saidUnaskable bool
	// question is the one the node last answered for the stop under way (claimed).
	question string
}

// run settles and judges every idleEvery until ctx ends; a stopper with no judge does nothing
// more once nothing is recorded, and waits for ctx, since its loop's early end would read as one
// that stopped doing its job.
func (s *idleStopper) run(ctx context.Context) {
	tick := time.NewTicker(idleEvery)
	defer tick.Stop()

	for {
		if done := s.once(ctx); done {
			<-ctx.Done()

			return
		}

		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// once settles any stop recorded, and otherwise judges and, where it may, stops. It answers
// whether a stopper with no judge is done.
func (s *idleStopper) once(ctx context.Context) bool {
	settled, recorded := s.settle(ctx)

	switch {
	case !settled:
		return false
	case s.judge == nil:
		return !recorded
	}

	if v := s.judge.judge(ctx); v.Stop && s.mayStop && !s.now().Before(s.nextTry) && s.askable() {
		// A STOP THAT RETURNS DID NOT SEE ITSELF THROUGH, since one that did ends this process.
		if s.stop(ctx, v) {
			s.tries++
			s.nextTry = s.now().Add(min(idleRetryAfter<<min(s.tries-1, 8), idleRetryMax))
		}
	}

	return false
}

// askable says the judged node can be asked to read its host's upgrade claim again, before anything is
// cordoned for a stop: one on an older wire can never prove its host free, and one registered again since
// it was judged, or registering now, is another registration's answer. NO TRY IS CHARGED where it cannot, nor where a busy
// plane gives no word: nothing was begun, so the next judgement asks again.
func (s *idleStopper) askable() bool {
	c, held := s.judge.plane.ContactOf(s.judge.node)
	if held && c.Asked && c.InContact && c.Epoch == s.judge.nodeEpoch {
		s.saidUnaskable = false

		return true
	}

	// SAID ONCE while it lasts, since it is judged every half minute.
	if held && !c.Asked && !s.saidUnaskable {
		s.saidUnaskable = true
		s.log.Warn("the deployment is idle, but its node is on a release that cannot be asked to read its host's "+
			"upgrade claim again; the host stays up until the node is upgraded", "node", s.judge.node)
	}

	return false
}

// settle undoes a stop an earlier process, or this one, recorded and did not see through. It
// answers whether none is recorded now, and then whether one was read at all; a stop that cannot
// be read, or one held, is not settled.
func (s *idleStopper) settle(ctx context.Context) (bool, bool) {
	// WHILE A STOP ASKED BEFORE THIS PROCESS STARTED MAY YET LAND, nothing a start finds is settled.
	landing := s.now().Sub(s.started) < idleLandWithin

	// WHAT AN EARLIER PROCESS LEFT UNFLUSHED is flushed before anything is judged of it: a record
	// whose write, or a removal whose unlink, landed with its flush failed reads the same as a
	// durable one.
	if !s.flushed {
		switch err := s.marks.Flush(); {
		case errors.Is(err, idlestopmark.ErrNotARecord):
			// NOTHING OF BILLET'S TO FLUSH: the directory is a link or no directory, which a stop never
			// begins beside and the reader takes for no record of billet's.
			s.log.Warn("the host's idle-stop record's directory is no directory billet keeps a record in; no idle "+
				"stop begins beside it", "error", err)

			s.flushed = true
		case err != nil:
			s.log.Warn("the host's idle-stop record's directory could not be flushed; the next pass flushes it, and "+
				"no idle stop begins until one does", "error", err)

			// PAST A LANDING the ledger's stop is settled all the same, so a directory that never
			// flushes does not strand its cordon.
			if landing {
				return false, true
			}
		default:
			s.flushed = true
		}
	}

	st, found, err := s.ledger.RecordedIdleStop(ctx)
	if err != nil {
		// A CONTROLLER THAT IS ENDING, as one its own stop shuts down, is not a host that stays up.
		if ctx.Err() == nil {
			s.log.Warn("the idle stop could not read the stop it recorded; the host stays up", "error", err)
		}

		return false, true
	}

	if !found {
		// A RECORD THE LEDGER DOES NOT BACK goes: a stop that never began, or one ended between the
		// ledger's word and the record's removal, and a removal whose flush is owed is flushed. One
		// that could not be removed keeps this loop settling, since a record left keeps every
		// converge out. ANYTHING AT THE RECORD'S NAME THAT IS NO RECORD is not billet's to remove:
		// it is said, and kept, and the converge guard refuses beside it until a person does. One
		// that could not be read at all is asked again, never taken for either.
		switch _, marked, err := s.marks.Read(); {
		case errors.Is(err, idlestopmark.ErrNotARecord):
			s.log.Warn("something at the host's idle-stop record's name is no record of billet's; it is kept, and "+
				"a converge waits until it is removed by hand", "error", err)

			if !s.flushOwed() {
				return false, true
			}
		case err != nil:
			s.log.Warn("the host's idle-stop record could not be read; it is read again next pass", "error", err)

			return false, true
		case marked && landing:
			// AN UNBACKED RECORD A START FINDS is held as an asked stop is: a ledger recovered from
			// before its stop no longer records one EC2 may have been asked for, and the record is
			// the only word of it left. A stop this process refused or undid removes its own.
			return false, true
		case marked || s.unmarkOwed:
			if !s.unmark(ctx) {
				return false, true
			}
		}

		// NOT SETTLED UNTIL THE DIRECTORY IS FLUSHED ONCE, so no stop begins over what may not last.
		return s.flushed, !s.flushed
	}

	// AND ONE IT DOES IS THERE: written where a stop recorded before its record was (an earlier
	// release), or one was removed by hand. WHAT IS THERE IS NEVER WRITTEN OVER, whatever it is: it
	// keeps a converge out as the ledger's own record would, and settling removes a record of billet's.
	switch mark, marked, err := s.marks.Read(); {
	case errors.Is(err, idlestopmark.ErrNotARecord):
		s.log.Warn("something at the host's idle-stop record's name is no record of billet's; it is kept, and "+
			"a converge waits until it is removed by hand", "error", err)
	case err != nil:
		// WHILE A STOP MAY YET LAND NOTHING IS SETTLED ON A RECORD THAT COULD NOT BE READ: it may be a
		// later stop's than the ledger's. PAST THAT the ledger's is settled all the same, so a record
		// this server can never read does not strand its node's cordon (#2418); the record is kept, and
		// no stop begins until it is read.
		s.log.Warn("the host's record of a recorded idle stop could not be read; it is read again next pass",
			"error", err)

		if landing {
			return false, true
		}
	case marked && s.owedMark != nil && mark == *s.owedMark:
		// THIS PROCESS'S OWN, published with its directory's flush failed.
		if err := s.marks.Flush(); err != nil {
			s.log.Warn("the host's record of a recorded idle stop could not be flushed; the next pass flushes it",
				"error", err)
		} else {
			s.owedMark = nil
		}
	case marked && landing:
		// ANY OTHER RECORD A START FINDS is held unchanged, the ledger's stop with it, whatever phase
		// the ledger says and whichever stop it names: a ledger recovered from before a later stop
		// records an earlier one, on the same boot as often as not, since one that never asked EC2
		// left the host running, and the record may be the only word of a stop EC2 was asked for that
		// may land yet. UNLESS EC2 STARTED THIS HOST SINCE, which it does only once a stop has
		// landed: a host its wake started takes work at once, not three minutes on.
		if !s.startedSince(ctx, st, mark) {
			return false, true
		}

		landing = false
	case !marked:
		m := idlestopmark.New(s.rebuiltBoot(st), st.Instance, beganAt(st, s.now()))
		s.owedMark = &m

		switch err := s.marks.Write(m); {
		case err == nil:
			s.owedMark = nil
		case landing || errors.Is(err, fs.ErrExist):
			s.log.Warn("the host's record of a recorded idle stop could not be written; it is read again next pass",
				"error", err)

			return false, true
		default:
			// PAST A STOP'S LANDING THERE IS NOTHING LEFT TO KEEP A CONVERGE OUT FOR, so a directory
			// that takes no record does not strand the cordon.
			s.log.Warn("the host's record of a recorded idle stop could not be written; its time to "+
				"land past, the stop is settled next without it", "error", err)
		}
	}

	switch {
	case landing:
		// WHATEVER ITS PHASE, ON THIS BOOT OR AFTER A BOOT: a record short of its ask may be a recovered
		// ledger's, archived before it or before a later stop, and a reboot of the guest's own proves
		// nothing of a stop EC2 was asked for, which may land yet. So it lands as an asked one does, its
		// cordon and its host record held (which keep a converge out, #2329) until the stop has had the
		// time to.
		return false, true
	case st.Phase == alloc.IdleStopCordoned:
		// THE STOP NEVER WROTE ITS WAKE, so never asked EC2, on this boot or another: a controller
		// ended mid-way, or the host booted again before the stop went further.
		s.undo(ctx, st, true, "an idle stop ended before it asked EC2 to stop its host")
	default:
		// ITS TIME TO LAND IS PAST AND THIS HOST RUNS: its cordon is lifted, whatever boot this is, which
		// only names what happened. Its wake is kept, which starts a running host to no effect, since a
		// stop that lands late still wakes.
		why := "an idle stop EC2 may have been asked for did not stop its host"

		switch boot, err := s.bootID(); {
		case err != nil:
			why = "an idle stop EC2 may have been asked for is past its time to land, and this boot's id could not " +
				"be read to tell whether its host was started again"
		case boot != st.BootID:
			why = "the host was started again after its idle stop"
		}

		s.undo(ctx, st, false, why)
	}

	return false, true
}

// stop carries out a verdict to stop.
func (s *idleStopper) stop(ctx context.Context, v idlestop.Verdict) bool {
	release, lock, err := s.exclusion(ctx)

	switch {
	case hostauthority.LockUnopenable(err):
		// NOT ANOTHER COMMAND'S: a lock this server may not open, on a host no installer prepared,
		// keeps every stop from it until the host is prepared or the lock's ownership repaired.
		s.log.Warn("the host's authority lock cannot be opened by this server; no idle stop can take it until "+
			"the host is prepared (billet local up) or the lock's ownership is repaired; the host stays up",
			"error", err)

		return true
	case err != nil:
		s.log.Info("the host's authority is held, by an operator's command or a retirement; the host stays up",
			"error", err)

		return true
	}

	defer func() {
		if err := release(); err != nil {
			s.log.Warn("could not release the host's authority after an idle stop", "error", err)
		}
	}()

	instance, err := s.instance(ctx)
	if err != nil {
		s.log.Warn("the idle stop could not read this host's instance id; the host stays up", "error", err)

		return true
	}

	boot, err := s.bootID()
	if err != nil {
		s.log.Warn("the idle stop could not read this boot's id; the host stays up", "error", err)

		return true
	}

	// THE WAKE AT SCHEDULER'S OWN PRECISION, a whole second, so every lead the stop measures is the
	// schedule's own.
	wake := v.Wake.UTC().Truncate(time.Second)

	node := s.judge.node
	if node == "" || v.Wake.IsZero() {
		s.log.Warn("the idle stop's verdict named no node or no wake; the host stays up")

		return true
	}

	since := s.now()
	name := fmt.Sprintf("%s-%020d", s.cfg.Prefix, since.UnixNano())

	// NOTHING THERE BEFORE IT: what is no record of billet's, or cannot be read, is never written
	// over, and a record a settling pass has not yet removed is another stop's.
	switch _, marked, err := s.marks.Read(); {
	case err != nil:
		s.log.Warn("the host's idle-stop record's name could not be read as free; the host stays up", "error", err)

		return true
	case marked:
		s.log.Warn("the host holds a record of an earlier idle stop; the host stays up")

		return true
	}

	// ASKABLE STILL, now that what the stop reads of its host is read: a node that withdrew meanwhile
	// would hold a cordon for the whole wait it never answers.
	if !s.askable() {
		return false
	}

	// THE HOST'S RECORD BEFORE THE LEDGER'S (#2329): the converge guard publishes its claim and then
	// reads this record, and the stop writes it and then reads the claim its node reports, so a
	// converge and a stop are ordered by one of them seeing the other. No record, no stop.
	mark := idlestopmark.New(boot, instance, since)

	// AND WHEN EC2 LAST STARTED THE HOST, so the start its wake makes is told from this one. Unread, the
	// stop goes on, and the next start waits out its landing.
	switch on, started, err := s.instanceStarted(ctx); {
	case err != nil:
		s.log.Warn("when EC2 last started this host could not be read; the host's next start holds this stop for "+
			"the time it may take to land", "error", err)
	case on != instance:
		// ANOTHER INSTANCE'S START, paired with this one, could pass for an earlier start of its own.
		s.log.Warn("EC2 named another instance when asked when this host was started; the host's next start holds " +
			"this stop for the time it may take to land")
	default:
		mark = mark.WithStart(started)
	}

	if err := s.marks.Write(mark); err != nil {
		s.log.Warn("the idle stop could not write the host's record of it; the host stays up", "error", err)

		return true
	}

	st, err := s.ledger.BeginIdleStop(ctx, alloc.IdleStopPlan{
		Node: node, Schedule: name, Group: s.cfg.Group, Instance: instance, BootID: boot, WakeAt: wake,
		HeldRoom: s.judge.heldRoom,
	})
	if err != nil {
		s.log.Info("the idle stop could not begin; the host stays up", "error", err)

		// REMOVED ONLY WHERE THE LEDGER PROVED IT RECORDS NO STOP: a refusal. One already under way
		// is the ledger's, and an error that could not tell may have committed; a settling pass
		// removes the record once the ledger is read to record none.
		if errors.Is(err, alloc.ErrIdleStopRefused) {
			s.unmark(ctx)
		}

		return true
	}

	s.question = ""

	s.log.Info("the deployment is idle; its host is stopping", "node", node, "wake", st.WakeAt, "schedule", name)

	if why := s.reprove(ctx, st, since); why != "" {
		s.undo(ctx, st, false, why)

		return true
	}

	w := awsscheduler.Wake{
		Name: name, Group: st.Group, At: st.WakeAt, Instance: instance, RoleARN: s.cfg.Role,
		DeadLetterARN: s.cfg.DeadLetter, Retries: awsscheduler.MaxRetries, MaxAge: idleWakeAge,
	}

	if why := s.writeWake(ctx, w); why != "" {
		s.undo(ctx, st, true, why)

		return true
	}

	if st, err = s.ledger.AdvanceIdleStop(ctx, st, alloc.IdleStopWakeWritten); err != nil {
		s.undo(ctx, st, true, "the idle stop could not record its wake: "+err.Error())

		return true
	}

	// EVERY CONDITION AGAIN, the ledger first and the edge last: what arrived while the wake was
	// written is not let through.
	if why := s.reprove(ctx, st, since); why != "" {
		s.undo(ctx, st, true, why)

		return true
	}

	// THE DEPLOYMENT OFF THE HOST BEFORE THE HOST STOPS (#2256 part D), under the lock the stop
	// holds: a host that stops and never starts again takes nothing with it. What the backup took
	// of the clock the proof before each ask weighs again.
	within := s.backupWithin
	if within == 0 {
		within = idleBackupWithin
	}

	backupCtx, cancel := context.WithTimeout(ctx, within)
	archive, err := s.backup(backupCtx, lock)

	if err == nil {
		err = backupCtx.Err()
	}

	if dl, ok := backupCtx.Deadline(); err == nil && ok && !time.Now().Before(dl) {
		err = context.DeadlineExceeded
	}

	cancel()

	if err != nil {
		s.undo(ctx, st, true, "the deployment could not be backed up off the host: "+err.Error())

		return true
	}

	s.log.Info("the deployment is backed up off the host before it stops", "archive", archive)

	// THE WAKE READ AGAIN, after the minutes the backup took: what starts the host is proved there
	// immediately before the stop is recorded asked, the ledger, the clock and the edge proved
	// again before each ask.
	if why := s.readWake(ctx, w); why != "" {
		s.undo(ctx, st, true, why)

		return true
	}

	if st, err = s.ledger.AdvanceIdleStop(ctx, st, alloc.IdleStopStopAsked); err != nil {
		s.undo(ctx, st, true, "the idle stop could not record its ask: "+err.Error())

		return true
	}

	s.ask(ctx, st, w, since)

	return true
}

// reprove proves every condition of a stop under way: its host's upgrade claim read again and none,
// then the ledger, the plane, the clock and the edge judged again. "" when it may go on, else why not.
func (s *idleStopper) reprove(ctx context.Context, st alloc.IdleStop, since time.Time) string {
	if why := s.claimed(ctx, st, since); why != "" {
		return why
	}

	return s.judgeAgain(ctx, st, since)
}

// claimed asks the stop's node to read its host's upgrade claim again and waits for its answer, a new
// question each time: "" once a claim of none carries it, else why the stop may not go on. The
// question is asked after the stop's cordon and its host's record are committed, so the claim was read
// after them.
func (s *idleStopper) claimed(ctx context.Context, st alloc.IdleStop, since time.Time) string {
	deadline := s.now().Add(idleClaimWithin)
	s.question = ""
	asked := ""

	for {
		if why := s.quiet(since); why != "" {
			return why
		}

		c, held := s.judge.plane.ContactOf(st.Node)
		if held && c.ClaimStop == st.BeganAt && c.ClaimRefused {
			return "the node said its host's upgrade claim is held, or could not be read"
		}

		if held && (c.Epoch != s.judge.nodeEpoch || !c.Asked) {
			return "the node registered again as the stop asked it for its host's upgrade claim"
		}

		// THE BOUND AFTER THE READ, so neither a poll that woke late nor a read that waited on the
		// plane takes an answer that came after it.
		if !s.now().Before(deadline) {
			return "the node reported no upgrade claim it read since it was asked"
		}

		switch {
		case asked == "":
			asked, _ = s.judge.plane.AskClaim(st.Node, st.BeganAt, s.judge.nodeEpoch)
		case held && c.ClaimStop == st.BeganAt && c.ClaimAnswered == asked:
			s.question = asked

			return ""
		}

		if err := s.sleep(ctx, min(idleClaimPoll, deadline.Sub(s.now()))); err != nil {
			return "the controller is stopping"
		}
	}
}

// claimStands says the answer claimed took still stands, no refusal since, and the plane holds the
// node as the judge last proved it: at the registration the ledger held, in contact, alone and running
// nothing. False where the plane gives no word.
func (s *idleStopper) claimStands(st alloc.IdleStop) bool {
	c, held := s.judge.plane.ContactOf(st.Node)

	return held && s.question != "" && c.ClaimStop == st.BeganAt && c.ClaimAnswered == s.question && !c.ClaimRefused &&
		c.Epoch == s.judge.nodeEpoch && c.InContact && c.RunsNothing && c.Alone
}

// judgeAgain judges again, with the stop's own cordon set aside and required to stand: the same
// node, idle, its answered claim still standing, a wake no earlier than the one recorded,
// that recorded wake still far enough ahead to be the host's, and the edge quiet since the stop
// began. "" when it may go on, else why not.
func (s *idleStopper) judgeAgain(ctx context.Context, st alloc.IdleStop, since time.Time) string {
	began := s.now()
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
	case !s.claimStands(st):
		return "the node's claim read since the cordon is no longer the one the plane keeps"
	case v.Wake.Before(st.WakeAt):
		return "work came due before the wake the stop recorded"
	}

	if why := s.quiet(since); why != "" {
		return why
	}

	// THE BOUNDS ONCE EVERY PART IS READ, the edge last among them.
	switch now := s.now(); {
	case now.Sub(began) > idleObserveWithin:
		// ITS PARTS READ TOO FAR APART to be one moment's.
		return "the second look took too long to judge"
	case st.WakeAt.Sub(now) < idlestop.MinWakeLead:
		return "the wake the stop recorded is too near to be the host's"
	}

	return ""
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

// readWake reads w back: "" while Scheduler still answers it as written, else why not.
func (s *idleStopper) readWake(ctx context.Context, w awsscheduler.Wake) string {
	got, err := s.wake.Get(ctx, w.Name, w.Group)
	if err != nil {
		return "the wake could not be read again: " + err.Error()
	}

	if !got.Is(w) {
		return "the wake read again is not the one written"
	}

	return ""
}

// ask asks EC2 to stop the instance, each time only once the whole proof holds again, and waits
// to be ended by the stop. Before the first ask a failed proof undoes the stop whole; after it,
// whatever EC2 answered, the wake is kept and the cordon held for the stop's time to land.
func (s *idleStopper) ask(ctx context.Context, st alloc.IdleStop, w awsscheduler.Wake, since time.Time) {
	asked, instance := false, w.Instance

	// landed is when the last request EC2 was sent has had its time to land: a proof waited for and
	// failed since holds the cordon no longer for it.
	var landed time.Time

	for attempt := range idleStopAsks {
		if attempt > 0 {
			if err := s.sleep(ctx, idleAskApart); err != nil {
				break
			}
		}

		// THE NODE'S ANSWER FIRST, THE ONE PART THAT IS WAITED FOR, then the wake, the ledger and the
		// edge, before every ask: a host is never asked to stop with nothing proved to start it again.
		why := s.claimed(ctx, st, since)
		if why == "" {
			why = s.readWake(ctx, w)
		}

		if why == "" {
			why = s.judgeAgain(ctx, st, since)
		}

		if why != "" {
			if !asked {
				s.undo(ctx, st, true, why)

				return
			}

			s.log.Info("the idle stop asks EC2 no more", "reason", why)

			break
		}

		askCtx, cancel := context.WithTimeout(ctx, idleAskWithin)
		state, err := s.ec2.Stop(askCtx, instance)
		cancel()

		asked, landed = true, s.now().Add(idleLandWithin)

		if err == nil {
			s.log.Info("EC2 is stopping this host", "instance", instance, "state", state, "wake", st.WakeAt)

			break
		}

		// NOT EVEN A REFUSAL IS PROOF NOTHING WAS DONE: an earlier ask, or a proxy's own retry
		// of this one, may have been taken with its answer lost.
		s.log.Warn("EC2 did not say it is stopping this host", "error", err)
	}

	// THE HOST'S SHUTDOWN ENDS THIS PROCESS: one still running past the bound was not stopped.
	if s.sleep(ctx, landed.Sub(s.now())) != nil {
		return
	}

	s.undo(ctx, st, false, "this host still runs after EC2 was asked to stop it")
}

// deleteOwnWake deletes the stop's wake only once Scheduler answers, under its name, the very wake
// the stop wrote: another's under that name, one that cannot be read, or one this controller can no
// longer describe (its wake configuration gone) is left. A WAKE LEFT BEHIND STARTS A RUNNING HOST,
// which does nothing, and deletes itself once it has fired; one deleted that was not ours strands
// whatever it was to start.
func (s *idleStopper) deleteOwnWake(ctx context.Context, st alloc.IdleStop) {
	got, err := s.wake.Get(ctx, st.Schedule, st.Group)

	switch {
	case errors.Is(err, awsscheduler.ErrNotFound):
		return
	case err != nil:
		s.log.Warn("the idle stop's wake could not be read to delete it; it is left, and will start a running "+
			"host, which does nothing", "schedule", st.Schedule, "error", err)

		return
	case !got.Is(s.wakeOf(st)):
		s.log.Warn("the schedule under the idle stop's wake's name is not the wake it wrote; it is left",
			"schedule", st.Schedule)

		return
	}

	if err := s.wake.Delete(ctx, st.Schedule, st.Group); err != nil && !errors.Is(err, awsscheduler.ErrNotFound) {
		s.log.Warn("the idle stop's wake could not be deleted; it will start a running host, which does "+
			"nothing", "schedule", st.Schedule, "error", err)
	}
}

// wakeOf is the wake the stop st wrote, as this controller's wake configuration describes it.
func (s *idleStopper) wakeOf(st alloc.IdleStop) awsscheduler.Wake {
	return awsscheduler.Wake{
		Name: st.Schedule, Group: st.Group, At: st.WakeAt, Instance: st.Instance, RoleARN: s.cfg.Role,
		DeadLetterARN: s.cfg.DeadLetter, Retries: awsscheduler.MaxRetries, MaxAge: idleWakeAge,
	}
}

// undo lifts the stop's own cordon and forgets it, deleting its wake first where deleteWake
// says the stop never asked EC2. Each part runs to its own bound on a context that ended.
func (s *idleStopper) undo(ctx context.Context, st alloc.IdleStop, deleteWake bool, why string) {
	base := context.WithoutCancel(ctx)

	s.log.Info("the idle stop is undone; the host stays up", "reason", why, "schedule", st.Schedule)

	if deleteWake {
		dctx, cancel := context.WithTimeout(base, idleUndoWithin)
		s.deleteOwnWake(dctx, st)
		cancel()
	}

	ectx, cancel := context.WithTimeout(base, idleUndoWithin)
	defer cancel()

	lifted, err := s.ledger.EndIdleStop(ectx, st)

	switch {
	case err != nil:
		// THE RECORD STAYS while the ledger's does: the next pass tries again.
		s.log.Warn("the idle stop could not lift its cordon; the next pass tries again", "error", err)

		return
	case !lifted:
		s.log.Info("the idle stop's cordon was lifted already, or replaced by an operator's, which stays",
			"node", st.Node)
	}

	s.unmark(ectx)
}

// unmark removes the host's record of a stop the ledger no longer records, durably, reporting
// whether it is gone; one it could not remove, or whose removal it could not flush, is owed, keeps
// the converge guard waiting, and the next pass removes it.
func (s *idleStopper) unmark(context.Context) bool {
	// ONLY BILLET'S RECORD IS REMOVED: what is no record is kept, its owed flush paid alone, and what
	// could not be read is asked again.
	if _, ok := s.marks.(noMarks); ok {
		s.log.Info("the idle stop is settled in the ledger; this controller keeps no host record, so any at " +
			idlestopmark.Dir + " is another's")

		return true
	}

	switch _, marked, err := s.marks.Read(); {
	case errors.Is(err, idlestopmark.ErrNotARecord):
		s.log.Warn("something at the host's idle-stop record's name is no record of billet's; it is kept, and "+
			"a converge waits until it is removed by hand", "error", err)

		return s.flushOwed()
	case err == nil && !marked:
		// NOTHING THERE TO REMOVE: only a flush owed is paid.
		return s.flushOwed()
	case err != nil:
		s.unmarkOwed = true
		s.log.Warn("the host's record of an idle stop could not be read to remove it; a converge waits until "+
			"the next pass", "error", err)

		return false
	}

	if err := s.marks.Remove(); err != nil {
		s.unmarkOwed = true
		s.log.Warn("the host's record of an idle stop could not be removed, or its removal not made durable; "+
			"the next pass finishes it, and says so", "error", err)

		return false
	}

	s.unmarkOwed = false
	s.log.Info("the host's record of an idle stop is removed; a converge may begin")

	return true
}

// flushOwed flushes the record's directory where a removal's flush is owed, reporting whether
// none is owed now.
func (s *idleStopper) flushOwed() bool {
	if !s.unmarkOwed {
		return true
	}

	if err := s.marks.Flush(); err != nil && !errors.Is(err, idlestopmark.ErrNotARecord) {
		s.log.Warn("the removal of the host's record of an idle stop could not be flushed; the next pass "+
			"flushes it", "error", err)

		return false
	}

	s.unmarkOwed = false
	s.log.Info("the host's record of an idle stop is removed, its removal made durable")

	return true
}

// startedSince reports whether EC2 started this host again after the record mark of the ledger's own stop
// st was written, which proves that stop landed. A boot's change alone does not, since a guest may reboot
// itself with a stop still to land, and anything unread is no proof.
func (s *idleStopper) startedSince(ctx context.Context, st alloc.IdleStop, mark idlestopmark.Mark) bool {
	if mark.EC2StartedAt == "" || !mark.Names(st.BootID, st.Instance) {
		return false
	}

	instance, started, err := s.instanceStarted(ctx)
	if err != nil {
		s.log.Warn("when EC2 last started this host could not be read; an earlier idle stop is held for the time it "+
			"may take to land", "error", err)

		return false
	}

	return mark.StartedSince(instance, started)
}

// rebuiltBoot is the boot a record rebuilt for st names: THIS ONE, whichever the ledger names. The
// ledger may be recovered from before a later stop, asked for on this boot, whose record is lost, and
// the converge guard takes an earlier boot's record for spent once its host has been up a landing, which
// a controller's restart does not begin again (#2536). Where this boot cannot be read, the ledger's
// is named, which keeps a converge out only until this host has been up a landing.
func (s *idleStopper) rebuiltBoot(st alloc.IdleStop) string {
	boot, err := s.bootID()
	if err != nil {
		s.log.Warn("this boot's id could not be read; the host's record of an idle stop names the ledger's, which "+
			"a converge waits for only until this host has been up "+idlestopmark.LandWithin.String(), "error", err)

		return st.BootID
	}

	return boot
}

// beganAt is when the ledger says st began, or else now: the time a rebuilt record names.
func beganAt(st alloc.IdleStop, now time.Time) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, st.BeganAt); err == nil {
		return t
	}

	return now
}

// idleMarks is where the host's record of an idle stop is kept.
type idleMarks interface {
	// Write writes m only where nothing is at its name, never replacing what is.
	Write(m idlestopmark.Mark) error
	Remove() error
	Flush() error
	Read() (idlestopmark.Mark, bool, error)
}

// dirMarks keeps the record in a directory of its own (idlestopmark.Dir), and writes one only while
// that is on root's filesystem.
type dirMarks struct{ dir, root string }

// noMarks is a controller whose identity directory is not the packaged server's, which
// takes no stop (idleStopRefusal) and keeps no record: nothing at the record's name there is billet's.
type noMarks struct{}

func (noMarks) Write(idlestopmark.Mark) error          { return nil }
func (noMarks) Remove() error                          { return nil }
func (noMarks) Flush() error                           { return nil }
func (noMarks) Read() (idlestopmark.Mark, bool, error) { return idlestopmark.Mark{}, false, nil }

// marksFor is where a controller of identity directory dir keeps the host's record of a stop.
func marksFor(dir string) idleMarks {
	if !idlestopmark.Packaged(dir) {
		return noMarks{}
	}

	return dirMarks{dir: idlestopmark.Dir, root: "/"}
}

func (d dirMarks) Write(m idlestopmark.Mark) error {
	if err := idlestopmark.OnFilesystemOf(d.root, d.dir); err != nil {
		return err
	}

	return idlestopmark.Write(d.dir, m)
}

func (d dirMarks) Remove() error                          { return idlestopmark.Remove(d.dir) }
func (d dirMarks) Flush() error                           { return idlestopmark.Flush(d.dir) }
func (d dirMarks) Read() (idlestopmark.Mark, bool, error) { return idlestopmark.Read(d.dir) }
