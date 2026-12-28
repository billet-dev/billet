package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/state"
)

// A TARGET WHOSE SCALE SETS HAD NO SESSION FOR SOME MINUTES gets no assignment for the jobs
// queued meanwhile, whatever polls it, until something moves GitHub: measured 2026-12-26, all
// assigned after 45 s without a session and none after 6 minutes, and a runner started on any
// of the target's sets released every waiting one about a second after it began listening
// (docs/reference/records/assignment-protocol.md, U11, #2629). So after a gap not proved
// short, a control plane starts one runner a target, once.
const (
	// sessionGapProved is the longest gap measured to strand nothing. The limit itself is
	// somewhere under six minutes and not measured, so nothing longer counts as short.
	sessionGapProved = 45 * time.Second
	// gapOpenPatience is how long the recovery waits for every tier's session: past the 92 s
	// GitHub was measured to hold an abandoned one, so one tier that cannot open its own
	// does not keep the others' jobs waiting.
	gapOpenPatience = 3 * time.Minute
	// gapQuiet is how long after the last session opened, or the last launch ended, a target
	// starts nothing before the recovery does.
	gapQuiet = 10 * time.Second
	// gapQuietPatience bounds the wait for that quiet, which launches that hang or keep failing
	// would never give.
	gapQuietPatience = 5 * time.Minute
	// gapAnswerPatience bounds a tier's answer to the recovery's ask: past a whole long poll,
	// for a listener that cannot be woken in one.
	gapAnswerPatience = 90 * time.Second
	// gapRunnerListens is how long the recovery's runner is kept once GitHub says it is
	// online, and gapRunnerPatience how long it may take to be.
	gapRunnerListens  = time.Minute
	gapRunnerPatience = 10 * time.Minute
	gapInspectEvery   = 5 * time.Second
	// gapRetryEvery is how often a target with no room for the runner is asked again.
	gapRetryEvery = time.Minute
	// gapGivesWay is how long the runner gives way to every waiting job before one tier waits for
	// it in the ordinary order: that delays other jobs once, as one more job ahead of them would,
	// where jobs stranded behind a backlog that never ends wait until GitHub cancels them.
	gapGivesWay      = 10 * time.Minute
	gapInspectWithin = 20 * time.Second
	// gapStartedKept bounds the job runners looked at for one that listens.
	gapStartedKept = 20
	// gapPollHeld is the longest GitHub is taken to hold a poll: it held 1,464 with nothing to say
	// for 50 or 51 s each (2026-12-26, at capacity 3 to 5), and one out for longer it did not get.
	gapPollHeld = 55 * time.Second
	// gapFillSays is how often a target fill gives no turn is spoken of.
	gapFillSays = time.Hour
)

// ClosedSession is what a planned stop leaves the next start of one tier.
type ClosedSession struct {
	Tier       string
	ScaleSetID int64
	// ClosedAt is until when GitHub is taken to have had a poll (notePolled), which is before the
	// close was asked for. ZERO WHERE NO CLOSE WAS PROVED, which proves no gap short.
	ClosedAt time.Time
	// Owed is a stop that came before its own start's gap was answered: the target's jobs may
	// still be waiting, however short the next gap is.
	Owed bool
	// Runner is the lease of the runner this tier had started to answer it, or empty, for the
	// next start to go on with rather than start another.
	Runner string
	// Tried is this tier's runner having failed in the recovery Owed says is not over.
	Tried bool
	// GivenBack is the leases of the runners this tier started for a recovery and has not retired: the
	// next start retires those still there, since no count of jobs need ever call them surplus.
	GivenBack []string
}

// SessionGapStore keeps what a planned stop closed for the next start on this host.
type SessionGapStore interface {
	LastClosed() ([]ClosedSession, error)
	SaveClosed(closed []ClosedSession) error
}

// WithSessionGapRecovery has each start release the jobs a long gap without sessions left
// waiting at GitHub (#2629), its gap judged by what store holds.
func WithSessionGapRecovery(store SessionGapStore) ControlPlaneOption {
	return func(s *Server) { s.gapStore = store }
}

// gapRecovery is one target's recovery: what its listeners tell it, and the one runner it asks
// one of them for. Its loop runs beside the listeners and decides nothing of theirs.
type gapRecovery struct {
	log    *slog.Logger
	target string
	// order is the target's tiers as they are asked, the cheapest runner first.
	order []string

	mu    sync.Mutex
	tiers map[string]*gapTier
	// begun is the launches running, the recovery's own excepted, and moved when a session
	// last opened or a launch last began or ended.
	begun int
	moved time.Time
	// released is a runner of the target, started for a job since its last session opened, that
	// GitHub showed online or busy. started are those not seen yet, looked at one each
	// gapInspectEvery, and fresh the launches begun since that session opened.
	released bool
	started  []gapStarted
	fresh    map[string]bool
	nextLook time.Time
	// answered is this start's gap released, or never long. A STOP BEFORE THAT SAYS SO beside its
	// closes, or the next start would find a short gap and leave the jobs waiting.
	answered bool
	// ruledOut is a target that is owed nothing, whatever opens.
	ruledOut bool
	// resumed is the tier whose runner, started by the control plane before this one, is bought.
	resumed string
	// asked is the tier asked for a runner, until it answers or the ask is withdrawn.
	asked  string
	bought string // the lease bought for it
	buyer  string // the tier that bought it
	// own is the tier of every lease bought for the recovery and not retired yet, whose launches
	// release nothing by themselves, and counted the launches begun counts.
	own     map[string]string
	counted map[string]bool
	failed  bool   // its launch ended with nothing started
	up      bool   // its launch ended with its machine running
	kept    bool   // whether the pool must keep it
	buying  string // the tier buying it, so the ask is not withdrawn
	// opens counts the tiers whose session opened, covering how many had when the runner bought was,
	// and covered how many a recovery is done for: one that opens later is owed one of its own.
	opens    int
	covering int
	covered  int
	// unordered is a deployment whose admission order is fill, which gives no place a turn.
	unordered bool
	// place is the tier that waits for the runner in the ordinary order, or empty.
	place   string
	changed chan struct{}
	// asking is held by the one question to GitHub under way, which can outlast its asker.
	asking chan struct{}
}

// gapStarted is a runner started for a job, whose machine ran from at.
type gapStarted struct {
	tier, lease string
	at          time.Time
}

type gapTier struct {
	last   *ClosedSession
	wake   func()
	inspec RunnerInspector
	opened bool
	// grows is whether the tier could be given the runner once room is free, as it last answered,
	// and heard whether it answered since it was last asked.
	grows, heard bool
	// tried is that its runner failed in the recovery under way, for a stop to record.
	tried bool
	// openedAt is when its session was open; closedAt when the last start's was closed, zero
	// unless that is proved of the set it serves now.
	openedAt time.Time
	closedAt time.Time
}

func newGapRecovery(log *slog.Logger, target string, tiers []config.Tier, last []ClosedSession) *gapRecovery {
	r := &gapRecovery{log: log, target: target, tiers: make(map[string]*gapTier, len(tiers)),
		own:     make(map[string]string),
		counted: make(map[string]bool),
		fresh:   make(map[string]bool),
		changed: make(chan struct{}, 1), asking: make(chan struct{}, 1)}

	ordered := slices.Clone(tiers)
	slices.SortStableFunc(ordered, func(a, b config.Tier) int {
		return cmp.Or(cmp.Compare(rents(a), rents(b)), cmp.Compare(a.VCPU, b.VCPU),
			cmp.Compare(a.Memory, b.Memory), strings.Compare(a.Label, b.Label))
	})

	for i := range ordered {
		label := ordered[i].Label
		r.order = append(r.order, label)

		tier := &gapTier{}
		if at := slices.IndexFunc(last, func(c ClosedSession) bool { return c.Tier == label }); at >= 0 {
			tier.last = &last[at]
		}

		// THIS DEPLOYMENT'S OWN, whatever the gap was: it is idle, and may be the only slot's.
		if tier.last != nil {
			for _, leaseID := range tier.last.GivenBack {
				r.own[leaseID] = label
			}
		}

		r.tiers[label] = tier

		// KEPT FROM THE START, before any pool pass can call it surplus; run decides what it is.
		if tier.last != nil && tier.last.Owed && tier.last.Runner != "" && r.bought == "" {
			r.resumed, r.buyer, r.bought, r.kept, r.up = label, label, tier.last.Runner, true, true
			r.own[r.bought] = label
		}
	}

	return r
}

// rents ranks a tier by whether its runner could cost money: 0 on the deployment's own hosts
// alone, 1 when it may also go to a rented machine, 2 when it can go nowhere else.
func rents(t config.Tier) int {
	providers := t.AcceptableProviders()
	onHosts := 0

	for _, p := range providers {
		if p.RunsOnHost() {
			onHosts++
		}
	}

	switch onHosts {
	case len(providers):
		return 0
	case 0:
		return 2
	default:
		return 1
	}
}

// notify requires r.mu, or nothing at all: one pending notice is as good as many.
func (r *gapRecovery) notify() {
	select {
	case r.changed <- struct{}{}:
	default:
	}
}

// sessionOpened records a tier's first session, opened by at.
func (r *gapRecovery) sessionOpened(tier string, scaleSetID int64, at time.Time, wake func(), inspector RunnerInspector) {
	if r == nil {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	t := r.tiers[tier]
	if t == nil {
		return
	}

	t.opened, t.wake, t.inspec = true, wake, inspector

	r.opens++
	r.answered = false

	t.openedAt = at

	if t.last != nil && scaleSetID != 0 && t.last.ScaleSetID == scaleSetID {
		t.closedAt = t.last.ClosedAt
	}

	// A RUNNER STARTED BEFORE THIS SESSION is not counted on to release what waits for it.
	r.released, r.started = false, nil
	clear(r.fresh)
	r.moved = time.Now()
	r.notify()
}

// launchBegan and launchOver bracket every launch of a tier's.
func (r *gapRecovery) launchBegan(leaseID string) {
	if r == nil {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.own[leaseID] != "" {
		return
	}

	r.begun++
	r.counted[leaseID] = true
	r.fresh[leaseID] = true
	r.moved = time.Now()
}

func (r *gapRecovery) launchOver(tier, leaseID string, started bool) {
	if r == nil {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	switch {
	case leaseID == r.bought:
		r.failed, r.up = !started, started
	case r.counted[leaseID]:
		r.begun--
		r.moved = time.Now()

		// NOT THE RELEASE YET: its machine has still to boot and its runner to listen.
		if started && r.fresh[leaseID] && !r.released && len(r.started) < gapStartedKept {
			r.started = append(r.started, gapStarted{tier: tier, lease: leaseID, at: time.Now()})
		}

		delete(r.fresh, leaseID)
		delete(r.counted, leaseID)
	}

	r.notify()
}

// wants reports whether tier may buy the recovery's runner: the tier asked, or, whichever is, the
// one that waits in the ordinary order, which holds others back and so must be able to buy.
func (r *gapRecovery) wants(tier string) bool {
	if r == nil {
		return false
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	return r.wantsLocked(tier)
}

// wantsLocked requires r.mu.
func (r *gapRecovery) wantsLocked(tier string) bool {
	return r.asked != "" && r.buying == "" && (r.asked == tier || r.place == tier)
}

// claims reports whether tier may still buy, and from here the ask is its own until buys or
// declines: a runner bought after its ask was withdrawn would be retired before it had listened,
// and its start taken for the release.
func (r *gapRecovery) claims(tier string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.wantsLocked(tier) {
		return false
	}

	r.buying = tier

	return true
}

// buys names the lease tier bought for the ask it claimed, before it is launched.
func (r *gapRecovery) buys(tier, leaseID string) {
	r.mu.Lock()

	// ANOTHER TIER'S PLACE ENDS TOO, and it is woken to, since its record in the order holds others
	// back until it reconciles.
	var wake func()
	if r.place != "" && r.place != tier {
		wake = r.tiers[r.place].wake
	}

	r.asked, r.buying = "", ""
	r.buyer, r.bought, r.kept, r.failed, r.up = tier, leaseID, true, false, false
	// ITS WAIT IS OVER, and a pass before the recovery hears of this must not begin another.
	r.place = ""
	r.covering = r.opens
	r.own[leaseID] = tier
	r.notify()
	r.mu.Unlock()

	if wake != nil {
		wake()
	}
}

// declines answers an ask with no runner: the tier has no room for one now, and grows says
// whether room could give it one. A tier that waits in the ordinary order keeps its ask, to buy
// as soon as its turn comes, and one that no room could serve keeps no place.
func (r *gapRecovery) declines(tier string, grows bool) {
	r.mu.Lock()

	r.tiers[tier].grows, r.tiers[tier].heard = grows, true

	// THE TIER ASKED MAY HAVE LOOKED while this one was buying, and gone without an answer.
	var wake func()
	if r.buying == tier {
		r.buying = ""

		if asked := r.tiers[r.asked]; asked != nil && !asked.heard {
			wake = asked.wake
		}
	}

	if !grows && r.place == tier {
		r.place = ""
	}

	// NEVER WHILE ANOTHER TIER IS BUYING, whose runner nothing would then follow.
	if asked := r.tiers[r.asked]; asked != nil && asked.heard && r.buying == "" && r.place != r.asked {
		r.asked = ""
	}

	r.notify()
	r.mu.Unlock()

	if wake != nil {
		wake()
	}
}

// placed reports whether tier waits for the runner in the ordinary order.
func (r *gapRecovery) placed(tier string) bool {
	if r == nil {
		return false
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	return r.place == tier
}

// takesPlace has the first tier not tried that room could give the runner wait for it in the
// ordinary order, and returns that tier, or none, and whether it did not before. Any other gives
// its place up, and is woken to, since its record there holds other tiers back until it reconciles.
func (r *gapRecovery) takesPlace(tried map[string]bool) (string, bool) {
	r.mu.Lock()

	previous := r.place
	r.place = ""

	for _, label := range r.order {
		if t := r.tiers[label]; t.opened && t.grows && !tried[label] {
			r.place = label

			break
		}
	}

	place := r.place

	var wake func()
	if previous != "" && place != previous {
		wake = r.tiers[previous].wake
	}
	r.mu.Unlock()

	if wake != nil {
		wake()
	}

	return place, place != previous
}

// leavesPlace gives up the place in the ordinary order, and wakes the tier that had it, whose
// record there holds other tiers back until it reconciles.
func (r *gapRecovery) leavesPlace() {
	r.mu.Lock()

	var wake func()
	if r.place != "" {
		wake = r.tiers[r.place].wake
	}

	r.place = ""
	r.mu.Unlock()

	if wake != nil {
		wake()
	}
}

// keeps is the lease the pool must not retire as surplus, or empty.
func (r *gapRecovery) keeps() string {
	if r == nil {
		return ""
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.kept {
		return ""
	}

	return r.bought
}

// gaveBack reports whether the recovery started leaseID's runner and keeps it no more, or, asked of
// none, whether there is any such.
func (r *gapRecovery) gaveBack(leaseID string) bool {
	if r == nil {
		return false
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if leaseID != "" {
		return r.own[leaseID] != "" && (!r.kept || leaseID != r.bought)
	}

	return len(r.own) > 1 || len(r.own) == 1 && (!r.kept || r.own[r.bought] == "")
}

// retired forgets a runner of the recovery's that is gone, its row with it.
func (r *gapRecovery) retired(leaseID string) {
	if r == nil {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.own, leaseID)
}

// failedOn records that tier's runner was tried and released nothing.
func (r *gapRecovery) failedOn(tier string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.tiers[tier].tried = true
}

// begins forgets which tiers a recovery that is over tried. A NEXT START TRIES EACH AGAIN once every
// one had failed, since an operator who mended what failed them restarts.
func (r *gapRecovery) begins() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.forgetsTried()
}

// forgetsTried requires r.mu.
func (r *gapRecovery) forgetsTried() {
	for _, t := range r.tiers {
		t.tried = false
	}
}

// leaves is what a stop now leaves the next start, read at once.
func (r *gapRecovery) leaves(tier string) ClosedSession {
	r.mu.Lock()
	defer r.mu.Unlock()

	owed, runner := r.owesLocked(tier)

	var back []string
	for leaseID, buyer := range r.own {
		if buyer == tier {
			back = append(back, leaseID)
		}
	}
	slices.Sort(back)

	return ClosedSession{Owed: owed, Runner: runner, Tried: r.tiers[tier].tried, GivenBack: back}
}

// owesLocked reports whether a stop now leaves this target's gap unanswered, and the lease of the
// runner tier had started to answer it. It requires r.mu.
func (r *gapRecovery) owesLocked(tier string) (bool, string) {
	if r.ruledOut || r.answered || r.released {
		return false, ""
	}

	if !r.kept || r.failed || r.buyer != tier {
		return true, ""
	}

	return true, r.bought
}

// answer records what the last stop left as released, for the tiers whose sessions were open when
// the runner that did it was bought.
func (r *gapRecovery) answer(covered int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.covered = covered
	r.answered = covered == r.opens
}

// answeredByARelease reports whether a job's runner was seen to listen since the target's last
// session opened, which answers it.
func (r *gapRecovery) answeredByARelease() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.released {
		r.covered = r.opens
	}

	return r.released
}

// rulesOut ends a recovery that is not to run: nothing is owed, and a runner recorded under
// another target's is not kept.
func (r *gapRecovery) rulesOut() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.ruledOut, r.kept = true, false
}

// giveBack hands the recovery's runner to the pool, which retires it as any surplus idle runner,
// its capacity returned on proof that it is gone, or keeps it for the job it took.
func (r *gapRecovery) giveBack(label string) {
	r.mu.Lock()
	r.kept = false
	wake := r.tiers[label].wake
	r.mu.Unlock()

	if wake != nil {
		wake()
	}
}

// wait returns when something changed or after d, having looked at a job's runner if one is due,
// and reports false once ctx ends.
func (r *gapRecovery) wait(ctx context.Context, d time.Duration) bool {
	r.mu.Lock()
	if len(r.started) > 0 {
		d = min(d, time.Until(r.nextLook))
	}
	r.mu.Unlock()

	timer := time.NewTimer(max(d, 0))
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-r.changed:
	case <-timer.C:
	}

	r.look(ctx)

	return ctx.Err() == nil
}

// look asks GitHub about one runner started for a job, in turn, and records the release once one
// listens. One gone a while without having been seen to, or not seen in gapRunnerPatience, is
// looked at no more.
func (r *gapRecovery) look(ctx context.Context) {
	r.mu.Lock()

	if len(r.started) == 0 || time.Now().Before(r.nextLook) {
		r.mu.Unlock()

		return
	}

	next, opens := r.started[0], r.opens
	r.started = r.started[1:]
	r.nextLook = time.Now().Add(gapInspectEvery)
	inspector := r.tiers[next.tier].inspec
	r.mu.Unlock()

	if inspector == nil {
		return
	}

	runner, err := r.inspect(ctx, inspector, next.lease)
	ran := time.Since(next.at)

	r.mu.Lock()
	defer r.mu.Unlock()

	switch {
	case r.opens != opens:
		// A session opened meanwhile, and this one started before it.
	case err == nil && (runner.Online || runner.Busy):
		r.released, r.started = true, nil
	case ran < gapRunnerListens, ran < gapRunnerPatience && (err != nil || runner.Present):
		r.started = append(r.started, next)
	}
}

// run answers this start's gap: one runner of the target's, and one more for each time a tier's
// session opens after it was bought, since a set with none then may not have been released.
func (r *gapRecovery) run(ctx context.Context) {
	if !r.awaitSessions(ctx) {
		return
	}

	short := r.provedShort()
	if short && !r.owed() {
		r.answer(r.opened())

		return
	}

	tried := make(map[string]bool, len(r.order))

	// THE SAME GAP GOES ON over a short stop, and so does what was tried for it.
	for label, t := range r.tiers {
		if short && t.last != nil && t.last.Owed && t.last.Tried {
			tried[label] = true
			r.failedOn(label)
		}
	}

	if r.resumed != "" {
		done, ok := r.resume(ctx, short)
		if !ok {
			return
		}

		if done == resumeFailed {
			tried[r.resumed] = true
			r.failedOn(r.resumed)
		}

		if done == resumeListened && !r.awaitLate(ctx) {
			return
		}
	}

	for r.recover(ctx, tried) && r.awaitLate(ctx) {
		clear(tried)
		r.begins()
	}
}

func (r *gapRecovery) opened() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.opens
}

// awaitLate waits for a tier whose session opened too late for the recovery before it, and
// reports false once every one is open and the gap is answered, or ctx ended. AFTER A RECOVERY
// THAT FAILED it goes on looking, so a job's runner that listens later is not owed again.
func (r *gapRecovery) awaitLate(ctx context.Context) bool {
	for {
		r.mu.Lock()
		late, over := r.opens > r.covered, r.opens == len(r.order) && (r.answered || r.released)
		r.mu.Unlock()

		if late || over {
			return late
		}

		if !r.wait(ctx, gapOpenPatience) {
			return false
		}
	}
}

// What resume made of the last control plane's runner.
const (
	resumeNotCounted = iota
	resumeListened
	resumeFailed
)

// resume goes on with the runner the last control plane started, and reports false in ok once ctx
// ends. IT COUNTS ONLY IF IT IS SEEN TO COME ONLINE: over a long gap, or online or gone at the
// first look, it may have begun to listen while no session was open, and no such runner was ever
// measured to release anything. It is given back then, and its tier may be asked for another.
func (r *gapRecovery) resume(ctx context.Context, short bool) (int, bool) {
	r.mu.Lock()
	inspector := r.tiers[r.resumed].inspec
	r.covering = r.opens
	r.mu.Unlock()

	offline := false

	for until := time.Now().Add(gapAnswerPatience); short && inspector != nil && time.Now().Before(until); {
		runner, err := r.inspect(ctx, inspector, r.bought)
		if err == nil {
			offline = runner.Present && !runner.Online && !runner.Busy

			break
		}

		if !r.wait(ctx, gapInspectEvery) {
			return resumeNotCounted, false
		}
	}

	if !offline {
		r.giveBack(r.resumed)

		return resumeNotCounted, ctx.Err() == nil
	}

	listened, ok := r.watch(ctx, r.resumed, r.bought)
	if listened {
		return resumeListened, ok
	}

	return resumeFailed, ok
}

// recover starts one runner of the target's, each tier not tried yet tried at most once, and
// reports false once ctx ends.
func (r *gapRecovery) recover(ctx context.Context, tried map[string]bool) bool {
	defer r.leavesPlace()

	var (
		said  bool
		short time.Time // when no tier first had room to spare, since the last try
		spoke time.Time // when fill's lack of a turn was last said
		stuck bool      // whether it was said that no tier is left that room could serve
	)

	// IN ALL, not every round, which would stretch how long the recovery gives way.
	quiet := time.Now().Add(gapQuietPatience)

	for {
		// A JOB'S RUNNER THAT MAY STILL LISTEN is waited for first.
		if !r.awaitQuiet(ctx, quiet) {
			return false
		}

		began := time.Now()

		// ASKED WHATEVER WAS TRIED: a runner started for a job while the last tier's failed answers
		// this, and pause below returns at once for it.
		if r.answeredByARelease() {
			return true
		}

		for _, label := range r.order {
			if tried[label] {
				continue
			}

			if r.answeredByARelease() {
				return true
			}

			buyer, leaseID, ok := r.ask(ctx, label)
			if !ok {
				return false
			}

			if leaseID == "" {
				continue
			}

			tried[buyer] = true
			short = time.Time{}
			r.leavesPlace()

			r.log.Info("started one runner to release jobs GitHub may have stopped assigning while this control "+
				"plane had no message session; it is retired in a minute unless a job takes it",
				"target", r.target, "tier", buyer, "lease", leaseID)

			if listened, ok := r.watch(ctx, buyer, leaseID); listened || !ok {
				return ok
			}

			r.failedOn(buyer)
		}

		if r.answeredByARelease() {
			return true
		}

		if r.exhausted(tried) {
			r.log.Error("jobs of this target may be waiting at GitHub with nothing to release them: this control "+
				"plane was away for longer than is proved safe, and the runner it tried on every tier did not come "+
				"online; queue any one job in the organization to release them, and see why the runners failed",
				"target", r.target, "tiers", r.order)

			return true
		}

		if !said {
			said = true

			r.log.Warn("jobs of this target may be waiting at GitHub, and no tier has room to spare now for the "+
				"one runner that would release them; it is asked for again until there is, and a runner started "+
				"for any job, or any one job queued in the organization, releases them too",
				"target", r.target, "again_every", gapRetryEvery)
		}

		if short.IsZero() {
			short = time.Now()
		}

		pause := gapRetryEvery - time.Since(began)

		if waited := time.Since(short); waited >= gapGivesWay {
			label, taken := r.takesPlace(tried)

			switch {
			case r.unordered && label != "":
				if spoke.IsZero() || time.Since(spoke) >= gapFillSays {
					spoke = time.Now()

					r.log.Warn("jobs of this target may be waiting at GitHub, and admission_order fill gives the "+
						"runner that would release them no turn while other jobs take every room that frees; queue "+
						"any one job in the organization to release them",
						"target", r.target, "waited", waited.Round(time.Second), "again_every", gapFillSays)
				}
			// ONE THAT FAILED AND NONE LEFT THAT CAN GROW is as good as every tier failed, though the
			// others are asked on.
			case label == "" && len(tried) > 0 && !stuck:
				stuck = true

				r.log.Error("jobs of this target may be waiting at GitHub with nothing to release them: the runner "+
					"tried for them did not come online, and no host could take one on the target's other tiers; "+
					"queue any one job in the organization to release them, and see why the runner failed",
					"target", r.target, "tiers", r.order, "again_every", gapRetryEvery)
			case taken && label != "":
				// ASKED AT ONCE, since its place holds others back from room it could not buy unasked.
				pause = min(pause, time.Second)

				r.log.Warn("no tier had room to spare for the runner that would release this target's jobs waiting "+
					"at GitHub, so one now waits for it in the ordinary order",
					"target", r.target, "tier", label, "waited", waited.Round(time.Second))
			}
		}

		// A ROUND A MINUTE, and the next at once after one a placed tier was asked in throughout.
		if !r.pause(ctx, pause) {
			return false
		}
	}
}

// exhausted reports whether every tier with a session was tried, which ends this recovery with
// nothing released: a tier that opens later begins another.
func (r *gapRecovery) exhausted(tried map[string]bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	for label, t := range r.tiers {
		if t.opened && !tried[label] {
			return false
		}
	}

	r.covered = r.opens
	r.forgetsTried()

	return true
}

// owed reports whether the last stop left this target's gap unanswered.
func (r *gapRecovery) owed() bool {
	for _, t := range r.tiers {
		if t.last != nil && t.last.Owed {
			return true
		}
	}

	return false
}

// pause waits for d, or for a runner of the target's to start, and reports false once ctx ends.
func (r *gapRecovery) pause(ctx context.Context, d time.Duration) bool {
	for until := time.Now().Add(d); time.Now().Before(until) && !r.isReleased(); {
		if !r.wait(ctx, time.Until(until)) {
			return false
		}
	}

	return ctx.Err() == nil
}

// provedShort reports whether the target's sessions were away for less than sessionGapProved,
// from the first one closed to the last one open. PROVED OR LONG: a tier with no session, no
// record or another set's, and a clock that went back, are all long.
func (r *gapRecovery) provedShort() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	var first, last time.Time

	for _, t := range r.tiers {
		if !t.opened || t.closedAt.IsZero() || t.openedAt.Before(t.closedAt) {
			return false
		}

		if first.IsZero() || t.closedAt.Before(first) {
			first = t.closedAt
		}
		if t.openedAt.After(last) {
			last = t.openedAt
		}
	}

	return last.Sub(first) < sessionGapProved
}

// awaitSessions waits until every tier's session opened, or the patience after the first is
// spent, and reports false once ctx ends.
func (r *gapRecovery) awaitSessions(ctx context.Context) bool {
	var deadline time.Time

	for {
		r.mu.Lock()
		var waiting []string
		for _, label := range r.order {
			if !r.tiers[label].opened {
				waiting = append(waiting, label)
			}
		}
		r.mu.Unlock()

		if len(waiting) == 0 {
			return true
		}

		if deadline.IsZero() && len(waiting) < len(r.order) {
			deadline = time.Now().Add(gapOpenPatience)
		}

		left := gapOpenPatience
		if !deadline.IsZero() {
			if left = time.Until(deadline); left <= 0 {
				r.log.Warn("some tiers of this target still have no message session, so what the others may be "+
					"owed after the time without one is asked for without them", "target", r.target,
					"tiers", waiting)

				return true
			}
		}

		if !r.wait(ctx, left) {
			return false
		}
	}
}

// awaitQuiet waits until a job's runner listens, which is all the recovery would do, or the target
// has no such runner to come and has neither opened a session nor run a launch for gapQuiet, or
// until.
func (r *gapRecovery) awaitQuiet(ctx context.Context, until time.Time) bool {
	for time.Now().Before(until) {
		r.mu.Lock()
		released, busy, left := r.released, r.begun > 0 || len(r.started) > 0, time.Until(r.moved.Add(gapQuiet))
		r.mu.Unlock()

		if released || (!busy && left <= 0) {
			return true
		}

		if busy {
			left = gapQuiet
		}

		if !r.wait(ctx, min(left, time.Until(until))) {
			return false
		}
	}

	return ctx.Err() == nil
}

func (r *gapRecovery) isReleased() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.released
}

// ask asks one tier for the runner, and returns the tier that bought it, which may be the one with
// a place instead, and its lease, or no lease.
func (r *gapRecovery) ask(ctx context.Context, label string) (string, string, bool) {
	r.mu.Lock()
	t := r.tiers[label]
	if !t.opened {
		r.mu.Unlock()

		return "", "", true
	}

	r.asked, r.buying, r.buyer, r.bought, r.kept, r.failed, r.up = label, "", "", "", false, false, false
	t.heard = false
	r.mu.Unlock()

	t.wake()

	deadline := time.Now().Add(gapAnswerPatience)

	for {
		r.mu.Lock()
		answered, silent := r.asked == "", false
		if !answered && r.buying == "" && (r.released || !time.Now().Before(deadline)) {
			r.asked, answered = "", true
			// A TIER THAT SAID NOTHING, its session failing or a message held, can take no turn, and
			// must not keep the place from one that could.
			if !t.heard {
				silent, t.grows = r.place == label, false
			}
			if silent {
				r.place = ""
			}
		}
		buyer, bought := r.buyer, r.bought
		r.mu.Unlock()

		if silent {
			t.wake()
		}

		if answered {
			return buyer, bought, true
		}

		// A PURCHASE UNDER WAY ENDS THE ASK ITSELF, however late it is.
		if !r.wait(ctx, max(time.Until(deadline), time.Second)) {
			return "", "", false
		}
	}
}

// watch follows the recovery's runner until it has listened long enough, then gives it back. It
// reports whether it ever listened, and false in ok once ctx ends, the runner still the
// recovery's for the next start to go on with.
func (r *gapRecovery) watch(ctx context.Context, label, leaseID string) (bool, bool) {
	r.mu.Lock()
	inspector, covering := r.tiers[label].inspec, r.covering
	r.mu.Unlock()

	began := time.Now()
	next := began

	var (
		online, gone time.Time
		over         bool // GitHub had no such runner for a minute, as it answered at both ends of it
	)

	for {
		r.mu.Lock()
		failed, up := r.failed, r.up
		r.mu.Unlock()

		now := time.Now()

		switch {
		case failed, over:
			r.giveBack(label)

			return false, true
		case !online.IsZero() && now.Sub(online) >= gapRunnerListens:
			r.giveBack(label)

			return true, true
		case online.IsZero() && now.Sub(began) >= gapRunnerPatience:
			r.log.Warn("the runner started to release this target's waiting jobs was never seen online at GitHub",
				"target", r.target, "tier", label, "lease", leaseID, "after", gapRunnerPatience)
			r.giveBack(label)

			return false, true
		}

		if !now.Before(next) {
			next = now.Add(gapInspectEvery)

			// NOT BEFORE ITS MACHINE RAN: it is registered first, and cannot listen until then.
			if online.IsZero() && up && inspector != nil {
				runner, err := r.inspect(ctx, inspector, leaseID)

				switch {
				case err != nil:
					// A question that failed says nothing and is asked again.
				case runner.Online || runner.Busy:
					online, gone = time.Now(), time.Time{}
					// GitHub was measured to release the jobs about a second after one listens.
					r.answer(covering)
				case runner.Present:
					gone = time.Time{}
				case gone.IsZero():
					// NEVER SEEN TO LISTEN, so its going is no release: billet removes the registration
					// of one that died too.
					gone = time.Now()
				default:
					over = time.Since(gone) >= gapRunnerListens
				}
			}
		}

		if over {
			continue
		}

		if !r.wait(ctx, time.Until(next)) {
			return false, false
		}
	}
}

// inspect asks GitHub what a runner is doing. ASIDE, one question at a time: the vendored client
// waits for its target's mutex under no context, and a stop must not wait with it.
func (r *gapRecovery) inspect(ctx context.Context, inspector RunnerInspector, leaseID string) (RunnerState, error) {
	asking, cancel := context.WithTimeout(ctx, gapInspectWithin)

	select {
	case r.asking <- struct{}{}:
	case <-asking.Done():
		cancel()

		return RunnerState{}, asking.Err()
	}

	type answer struct {
		runner RunnerState
		err    error
	}

	answered := make(chan answer, 1)

	go func() {
		defer cancel()
		defer func() { <-r.asking }()

		runner, err := inspector.InspectRunner(asking, provider.InstanceName(leaseID), 0)
		answered <- answer{runner: runner, err: err}
	}()

	select {
	case got := <-answered:
		return got.runner, got.err
	case <-asking.Done():
		// ITS ANSWER FIRST, which ends asking too.
		select {
		case got := <-answered:
			return got.runner, got.err
		default:
			return RunnerState{}, asking.Err()
		}
	}
}

// withSessionGapWatch joins a listener to its target's recovery and hands closed each session a
// planned stop proved closed.
func withSessionGapWatch(r *gapRecovery, closed func(ClosedSession)) Option {
	return func(l *Listener) { l.gap, l.gapClosed = r, closed }
}

// journaledInspector asks GitHub about a runner by the name and id its registration was journaled
// under, since GitHub may name one otherwise than it was asked to, or by the name asked until then.
type journaledInspector struct {
	RunnerInspector
	a *alloc.Allocator
}

func (i journaledInspector) InspectRunner(ctx context.Context, name string, id int64) (RunnerState, error) {
	if lease, ok := provider.LeaseOf(name); ok {
		runner, err := i.a.PoolRunnerByLease(ctx, lease)
		if err != nil && !errors.Is(err, alloc.ErrLeaseNotFound) {
			return RunnerState{}, fmt.Errorf("server: read how runner %s was registered: %w", name, err)
		}

		if err == nil && runner.RunnerName != "" {
			name, id = runner.RunnerName, runner.RunnerID
		}
	}

	return i.RunnerInspector.InspectRunner(ctx, name, id)
}

// noteOpened tells the recovery this listener's first session is open.
func (l *Listener) noteOpened() {
	inspector, ok := l.registry.(RunnerInspector)
	if !ok {
		inspector = nil
	} else if l.alloc != nil {
		inspector = journaledInspector{RunnerInspector: inspector, a: l.alloc}
	}

	now := time.Now()
	l.polled = polledAt{answered: now, until: now}
	l.gap.sessionOpened(l.tier, l.scaleSetID, now, l.wakeLoop, inspector)
}

// PollHolder is a Session that says when the request GitHub may be holding for its last poll was
// sent: zero once the client has retried it, since nothing says GitHub had a poll after that.
type PollHolder interface {
	PollHeldSince() time.Time
}

// polledAt is what a listener knows of its polls, on the loop's goroutine alone: when GitHub last
// answered one, or the first session opened, and until when it is taken to have had one.
type polledAt struct{ answered, until time.Time }

// notePolled records a poll that ended at ended with err.
//
// AN UNANSWERED POLL COUNTS ONLY WHERE GITHUB COULD STILL HOLD IT: cancelled, in its first request,
// for no longer than GitHub holds one, and sent before the silence ahead of it was a gap itself. AND
// NEVER MORE THAN gapPollHeld PAST THE LAST ANSWER, since nothing says that request arrived: that is
// the most a gap may wrongly be proved short by, whatever came before the request. Counting none would
// make a long gap of nearly every restart, and each starts a runner.
func (l *Listener) notePolled(session Session, ended time.Time, err error) {
	if err == nil || errors.Is(err, ErrNoMessage) {
		l.polled = polledAt{answered: ended, until: ended}

		return
	}

	holder, ok := session.(PollHolder)
	if !ok || !errors.Is(err, context.Canceled) {
		return
	}

	// No time is a poll out for longer than any.
	since := holder.PollHeldSince()
	if ended.Sub(since) <= gapPollHeld && since.Sub(l.polled.answered) < sessionGapProved {
		l.polled.until = l.polled.answered.Add(min(ended.Sub(l.polled.answered), gapPollHeld))
	}
}

// noteClosed hands on what a handoff that asked for its session's close leaves the next start.
//
// DATED FROM WHEN GITHUB LAST HAD A POLL, not from the close: a stop during an outage closes a session
// GitHub has heard nothing on for as long as it lasted (#2713).
//
// WHATEVER BECAME OF THE CLOSE, since the recovery's runners are there to retire either way, but
// nothing from a controller already replaced, whose successor has its own account.
func (l *Listener) noteClosed(outcome string) {
	if l.gapClosed == nil || l.fenced() {
		return
	}

	at := l.polled.until
	if outcome != handoffSessionClosed {
		at = time.Time{}
	}

	closed := l.gap.leaves(l.tier)
	closed.Tier, closed.ScaleSetID, closed.ClosedAt = l.tier, l.scaleSetID, at
	// CLOSED WHILE IT WAS BEING REOPENED: the set had none for longer than this close says.
	closed.Owed = closed.Owed || l.recoverCause != nil

	l.gapClosed(closed)
}

// buyForGap buys and launches the runner this target's recovery asks this tier for, and reports
// whether it did. Called with this tier's demand met.
//
// AT FIRST ONLY WHERE NO TIER WAITS for room it could take, and once this tier has a place, as any
// purchase in the ordinary order. Never published as demand either way, so it orders no rented
// host and is not work a drain waits for.
func (l *Listener) buyForGap(ctx context.Context, owes bool, admission alloc.TierAdmission) (bool, error) {
	if !l.gap.wants(l.tier) {
		return false, nil
	}

	l.mu.Lock()
	promised := len(l.acquiring) > 0
	l.mu.Unlock()

	// ITS OWN WORK COMES FIRST, and the runner started for that is as good. AND NOTHING WHERE THE
	// DEPLOYMENT TAKES NO WORK, where no wait of any length gives it room.
	if owes || promised || !l.admitting(ctx) || l.isDraining() || l.isQuiesced() ||
		(l.backgroundLaunches && l.launchRoom() == 0) {
		l.declineGap(false)

		return false, nil
	}

	protect, ok, grows := l.gapTurn(ctx, admission)
	if !ok {
		l.declineGap(grows)

		return false, nil
	}

	if !l.gap.claims(l.tier) {
		return false, nil
	}

	if err := l.backPoolSlotLeaving(ctx, protect); err != nil {
		l.declineGap(false)

		return false, err
	}

	lease, job, err := l.assignPoolSlot(ctx)
	if err != nil || lease == nil {
		l.declineGap(err == nil && grows)

		return false, err
	}

	l.gap.buys(l.tier, lease.ID)
	// ITS WAIT ENDS WITH ITS PURCHASE, this tier's own demand being met already.
	l.order.served(l.tier)

	return true, l.launchPool(ctx, []poolLaunch{{lease: lease, job: job}})
}

// declineGap answers the recovery's ask with no runner, and takes a wait that no room could end out
// of the order.
func (l *Listener) declineGap(grows bool) {
	l.gap.declines(l.tier, grows)

	if !grows {
		l.order.leavesGap(l.tier)
	}
}

// answerGapUncounted answers the recovery's ask for a tier GitHub has given no count of jobs, which
// no pool pass runs for: its session may open with none, and jobs that wait unannounced send none.
func (l *Listener) answerGapUncounted(ctx context.Context) error {
	placed := l.gap.placed(l.tier)
	if !placed {
		l.order.leavesGap(l.tier)
	}

	l.retireGivenBack(ctx)

	if !l.gap.wants(l.tier) {
		return nil
	}

	admission := l.admission(ctx)
	if placed && admission.CanGrow {
		l.order.waitsForGap(l.tier, admission)
		l.askForAHold(ctx, admission)
	}

	_, err := l.buyForGap(ctx, false, admission)

	return err
}

// retireGivenBack retires this tier's runners the recovery started and gave back, where no count of
// jobs lets a pool pass find them surplus. ONLY THOSE, since a tier with no count says nothing of any
// other, and GitHub refuses to remove one that runs a job. ASKED AGAIN AFTER EVERY EMPTY POLL, so
// what fails here is tried again and stops nothing.
func (l *Listener) retireGivenBack(ctx context.Context) {
	if l.alloc == nil || !l.gap.gaveBack("") {
		return
	}

	runners, err := l.alloc.PoolRunners(ctx, l.tier)
	if err != nil {
		l.log.Warn("could not read the runner pool to retire the runner started to release waiting jobs; it is "+
			"read again after the next poll", "tier", l.tier, "error", err)

		return
	}

	for i := range runners {
		if !l.gap.gaveBack(runners[i].LeaseID) || l.launchInFlight(runners[i].LeaseID) ||
			l.cleanupOwns(runners[i].LaunchRequestID) {
			continue
		}

		switch runners[i].Status {
		case alloc.PoolRunnerIdle:
			if err := l.alloc.RetirePoolRunner(ctx, runners[i].LeaseID); err != nil {
				l.log.Error("could not claim the recovery's runner to retire it", "tier", l.tier,
					"runner", runners[i].RunnerName, "error", err)

				continue
			}

			runners[i].Status = alloc.PoolRunnerRetiring
		case alloc.PoolRunnerRetiring:
		default:
			continue
		}

		l.retirePoolMember(ctx, runners[i])
	}
}

// gapTurn reports whether the recovery may buy its runner on this tier now, the waiting tiers
// whose room that purchase must leave, and whether room could ever give the tier one. It gives way
// to every tier that waits, or, once the tier waits for it in the ordinary order, only as any
// purchase does. READ AFRESH FOR EVERY TIER, whatever the order's policy reads for itself.
func (l *Listener) gapTurn(ctx context.Context, admission alloc.TierAdmission) ([]string, bool, bool) {
	view, err := l.alloc.AdmissionView(ctx)
	if err != nil {
		l.log.Warn("could not read what other tiers wait for, so the runner that would release jobs waiting at "+
			"GitHub is not bought now", "tier", l.tier, "error", err)

		return nil, false, false
	}

	grows := view[l.tier].CanGrow

	if !l.gap.placed(l.tier) && l.order != nil && l.order.wanted(l.tier, view) {
		return nil, false, grows
	}

	if !l.order.mayBuy(l.tier, admission) {
		protect := l.order.ahead(l.tier, admission)

		return protect, len(protect) > 0, grows
	}

	return nil, true, grows
}

// startGapRecoveries makes each target's recovery, for the listeners to be joined to, and runs
// it through run. A target none of whose sets this deployment served before has nothing waiting.
func (s *Server) startGapRecoveries(targets map[string]Target, served map[string]bool,
	run func(name string, fn func(context.Context)),
) {
	if s.gapStore == nil || (s.maxCapacity != nil && *s.maxCapacity == 0) {
		return
	}

	last, err := s.gapStore.LastClosed()
	if err != nil {
		s.log.Warn("could not read when the last control plane closed its message sessions, so the time without "+
			"one is taken as long", "error", err)

		last = nil
	}

	byTarget := make(map[string][]config.Tier)
	for i := range s.tiers {
		path := targets[s.tiers[i].Label].Config.Path()
		byTarget[path] = append(byTarget[path], s.tiers[i])
	}

	s.gaps = make(map[string]*gapRecovery, len(s.tiers))

	for _, path := range slices.Sorted(maps.Keys(byTarget)) {
		r := newGapRecovery(s.log, path, byTarget[path], last)
		r.unordered = !s.order.gates()

		for i := range byTarget[path] {
			s.gaps[byTarget[path][i].Label] = r
		}

		if served != nil && !served[strings.ToLower(path)] {
			r.rulesOut()

			continue
		}

		run("release of jobs stalled at "+path, func(ctx context.Context) {
			r.run(ctx)
			<-ctx.Done()
		})
	}
}

// servedTargets is the targets this deployment recorded a scale set for before this start, in lower
// case as GitHub compares them, or nil when that could not be read, which rules out none.
func (s *Server) servedTargets(ctx context.Context) map[string]bool {
	if s.gapStore == nil || s.completionStore == nil {
		return nil
	}

	records, err := s.completionStore.AllScaleSets(ctx)
	if err != nil {
		s.log.Warn("could not read which scale sets this deployment served before", "error", err)

		return nil
	}

	served := make(map[string]bool, len(records))
	for i := range records {
		served[strings.ToLower(records[i].Target)] = true
	}

	return served
}

func (s *Server) noteClosedSession(c ClosedSession) {
	s.closedMu.Lock()
	defer s.closedMu.Unlock()

	s.closed = append(s.closed, c)
}

// saveClosedSessions records what a planned stop closed, once every listener has stopped.
func (s *Server) saveClosedSessions() {
	s.closedMu.Lock()
	closed := slices.Clone(s.closed)
	s.closedMu.Unlock()

	if s.gapStore == nil || len(closed) == 0 {
		return
	}

	if err := s.gapStore.SaveClosed(closed); err != nil {
		s.log.Warn("could not record when this control plane closed its message sessions, so the next one may "+
			"start a runner it does not need", "error", err)
	}
}

// admitting reports whether this deployment takes new work. A read that fails says no, and the
// recovery asks again.
func (l *Listener) admitting(ctx context.Context) bool {
	admission, err := l.alloc.Admission(ctx)

	return err == nil && admission.Mode == state.AdmissionOpen
}
