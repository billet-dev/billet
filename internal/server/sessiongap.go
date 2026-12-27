package server

import (
	"cmp"
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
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
	// gapAnswerPatience bounds a tier's answer to the recovery's ask: past a whole long poll,
	// for a listener that cannot be woken in one.
	gapAnswerPatience = 90 * time.Second
	// gapRunnerListens is how long the recovery's runner is kept once GitHub says it is
	// online, and gapRunnerPatience how long it may take to be.
	gapRunnerListens  = time.Minute
	gapRunnerPatience = 10 * time.Minute
	gapInspectEvery   = 5 * time.Second
	gapInspectWithin  = 20 * time.Second
)

// ClosedSession is one tier's message session a planned stop proved closed.
type ClosedSession struct {
	Tier       string
	ScaleSetID int64
	// ClosedAt is read before the close was asked for, so a gap counted from it is never
	// shorter than the real one.
	ClosedAt time.Time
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
	// released is a runner of the target started since its sessions opened.
	released bool
	// settled is the recovery over, or never needed. ONLY THEN MAY A STOP RECORD ITS CLOSES: a
	// start that found a long gap and stopped before it answered it must not leave the next
	// one a short gap to find.
	settled bool
	// asked is the tier asked for a runner, until it answers or the ask is withdrawn.
	asked  string
	bought string // the lease bought for it
	// own is every lease bought for the recovery, whose launches release nothing by themselves.
	own    map[string]bool
	failed bool // its launch ended with nothing started
	up     bool // its launch ended with its machine running
	kept   bool // whether the pool must keep it

	changed chan struct{}
}

type gapTier struct {
	last   *ClosedSession
	wake   func()
	inspec RunnerInspector
	opened bool
	// openedAt is when its session was open; closedAt when the last start's was closed, zero
	// unless that is proved of the set it serves now.
	openedAt time.Time
	closedAt time.Time
}

func newGapRecovery(log *slog.Logger, target string, tiers []config.Tier, last []ClosedSession) *gapRecovery {
	r := &gapRecovery{log: log, target: target, tiers: make(map[string]*gapTier, len(tiers)),
		own:     make(map[string]bool),
		changed: make(chan struct{}, 1)}

	ordered := slices.Clone(tiers)
	slices.SortStableFunc(ordered, func(a, b config.Tier) int {
		return cmp.Or(boolRank(rentsFirst(a))-boolRank(rentsFirst(b)), cmp.Compare(a.VCPU, b.VCPU),
			cmp.Compare(a.Memory, b.Memory), strings.Compare(a.Label, b.Label))
	})

	for i := range ordered {
		label := ordered[i].Label
		r.order = append(r.order, label)

		tier := &gapTier{}
		if at := slices.IndexFunc(last, func(c ClosedSession) bool { return c.Tier == label }); at >= 0 {
			tier.last = &last[at]
		}

		r.tiers[label] = tier
	}

	return r
}

// rentsFirst reports whether a tier's first choice of backend is a machine paid for by the run.
func rentsFirst(t config.Tier) bool {
	providers := t.AcceptableProviders()

	return len(providers) > 0 && !providers[0].RunsOnHost()
}

func boolRank(b bool) int {
	if b {
		return 1
	}

	return 0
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

	t.openedAt = at

	if t.last != nil && scaleSetID != 0 && t.last.ScaleSetID == scaleSetID {
		t.closedAt = t.last.ClosedAt
	}

	// A RUNNER STARTED BEFORE THIS SESSION is not counted on to release what waits for it.
	r.released = false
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

	if r.own[leaseID] {
		return
	}

	r.begun++
	r.moved = time.Now()
}

func (r *gapRecovery) launchOver(leaseID string, started bool) {
	if r == nil {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	switch {
	case leaseID == r.bought:
		r.failed, r.up = !started, started
	case r.own[leaseID]:
	default:
		r.begun--
		r.moved = time.Now()
		r.released = r.released || started
	}

	r.notify()
}

// wants reports whether tier is asked for the recovery's runner.
func (r *gapRecovery) wants(tier string) bool {
	if r == nil {
		return false
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	return r.asked == tier && r.bought == ""
}

// buys names the lease tier bought for the recovery, before it is launched. It reports false
// when the ask was withdrawn meanwhile, and the lease is then the pool's like any other.
func (r *gapRecovery) buys(tier, leaseID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.asked != tier {
		return false
	}

	r.asked, r.bought, r.kept, r.failed, r.up = "", leaseID, true, false, false
	r.own[leaseID] = true
	r.notify()

	return true
}

// declines answers an ask with no runner: the tier has no room for one now.
func (r *gapRecovery) declines(tier string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.asked == tier {
		r.asked = ""
		r.notify()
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

// mayRecord reports whether a stop may record this target's sessions as closed.
func (r *gapRecovery) mayRecord() bool {
	if r == nil {
		return false
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	return r.settled
}

func (r *gapRecovery) settle() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.settled, r.kept = true, false
}

// wait returns when something changed or after d, and reports false once ctx ends.
func (r *gapRecovery) wait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(max(d, 0))
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-r.changed:
	case <-timer.C:
	}

	return ctx.Err() == nil
}

// run answers this start's gap, once.
func (r *gapRecovery) run(ctx context.Context) {
	if !r.awaitSessions(ctx) {
		return
	}

	if r.provedShort() {
		r.settle()

		return
	}

	if !r.awaitQuiet(ctx) {
		return
	}

	for _, label := range r.order {
		if r.isReleased() {
			break
		}

		leaseID, ok := r.ask(ctx, label)
		if !ok {
			return
		}

		if leaseID == "" {
			continue
		}

		listened, ok := r.watch(ctx, label, leaseID)
		if !ok {
			return
		}

		if listened {
			r.settle()

			return
		}
	}

	if !r.isReleased() {
		r.log.Warn("this control plane was away from GitHub for longer than is proved safe, and no tier of this "+
			"target could start a runner to release the jobs GitHub may have stopped assigning meanwhile; "+
			"the next runner started there should", "target", r.target)
	}

	r.settle()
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

// awaitQuiet waits until the target started a runner of its own, which is all the recovery
// would do, or has neither opened a session nor run a launch for gapQuiet.
func (r *gapRecovery) awaitQuiet(ctx context.Context) bool {
	for {
		r.mu.Lock()
		released, busy, left := r.released, r.begun > 0, time.Until(r.moved.Add(gapQuiet))
		r.mu.Unlock()

		if released || (!busy && left <= 0) {
			return true
		}

		if busy {
			left = gapQuiet
		}

		if !r.wait(ctx, left) {
			return false
		}
	}
}

func (r *gapRecovery) isReleased() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.released
}

// ask asks one tier for the runner, and returns the lease it bought, or none.
func (r *gapRecovery) ask(ctx context.Context, label string) (string, bool) {
	r.mu.Lock()
	t := r.tiers[label]
	if !t.opened {
		r.mu.Unlock()

		return "", true
	}

	r.asked, r.bought, r.kept, r.failed, r.up = label, "", false, false, false
	wake := t.wake
	r.mu.Unlock()

	wake()

	deadline := time.Now().Add(gapAnswerPatience)

	for {
		r.mu.Lock()
		answered := r.asked == ""
		if !answered && (r.released || !time.Now().Before(deadline)) {
			r.asked, answered = "", true
		}
		bought := r.bought
		r.mu.Unlock()

		if answered {
			return bought, true
		}

		if !r.wait(ctx, time.Until(deadline)) {
			return "", false
		}
	}
}

// watch follows the recovery's runner until it has listened long enough, and gives it back to
// the pool, which retires it as any surplus idle runner or keeps it for the job it took. It
// reports whether it ever listened.
func (r *gapRecovery) watch(ctx context.Context, label, leaseID string) (bool, bool) {
	r.log.Info("started one runner to release jobs GitHub may have stopped assigning while this control plane "+
		"had no message session; it is retired in a minute unless a job takes it",
		"target", r.target, "tier", label, "lease", leaseID)

	r.mu.Lock()
	t := r.tiers[label]
	inspector, wake := t.inspec, t.wake
	r.mu.Unlock()

	giveBack := func() {
		r.mu.Lock()
		r.kept = false
		r.mu.Unlock()

		wake()
	}

	began := time.Now()
	next := began

	var online time.Time

	for {
		r.mu.Lock()
		failed, up := r.failed, r.up
		r.mu.Unlock()

		now := time.Now()

		switch {
		case failed:
			giveBack()

			return false, true
		case !online.IsZero() && now.Sub(online) >= gapRunnerListens:
			giveBack()

			return true, true
		case online.IsZero() && now.Sub(began) >= gapRunnerPatience:
			r.log.Warn("the runner started to release this target's waiting jobs was never seen online at GitHub",
				"target", r.target, "tier", label, "lease", leaseID, "after", gapRunnerPatience)
			giveBack()

			return false, true
		}

		if !now.Before(next) {
			next = now.Add(gapInspectEvery)

			if online.IsZero() && r.listened(ctx, inspector, leaseID, up) {
				online = time.Now()
			}
		}

		if !r.wait(ctx, time.Until(next)) {
			return false, false
		}
	}
}

// listened asks GitHub whether the runner holds the connection a job is delivered over, or did:
// it is registered before its machine starts, and one gone since its machine ran took a job and
// ended. A question that failed says nothing and is asked again.
func (r *gapRecovery) listened(ctx context.Context, inspector RunnerInspector, leaseID string, up bool) bool {
	if inspector == nil {
		return false
	}

	asking, cancel := context.WithTimeout(ctx, gapInspectWithin)
	defer cancel()

	state, err := inspector.InspectRunner(asking, provider.InstanceName(leaseID), 0)

	return err == nil && (state.Online || state.Busy || (up && !state.Present))
}

// withSessionGapWatch joins a listener to its target's recovery and hands closed each session a
// planned stop proved closed.
func withSessionGapWatch(r *gapRecovery, closed func(ClosedSession)) Option {
	return func(l *Listener) { l.gap, l.gapClosed = r, closed }
}

// noteOpened tells the recovery this listener's first session is open.
func (l *Listener) noteOpened() {
	inspector, ok := l.registry.(RunnerInspector)
	if !ok {
		inspector = nil
	}

	l.gap.sessionOpened(l.tier, l.scaleSetID, time.Now(), l.wakeLoop, inspector)
}

// noteClosed hands on a session closed by a handoff, asked for at. Nothing is said of a target
// whose own gap is still unanswered.
func (l *Listener) noteClosed(outcome string, at time.Time) {
	if l.gapClosed == nil || outcome != handoffSessionClosed || !l.gap.mayRecord() {
		return
	}

	l.gapClosed(ClosedSession{Tier: l.tier, ScaleSetID: l.scaleSetID, ClosedAt: at})
}

// buyForGap buys and launches the runner this target's recovery asks this tier for, and reports
// whether it did. Called with this tier's demand met.
//
// NEVER A WAITER. It is bought only in this tier's turn and never recorded as demand, so it
// holds the line against no tier, orders no rented host, and is not work a drain waits for.
func (l *Listener) buyForGap(ctx context.Context, owes bool, admission alloc.TierAdmission) (bool, error) {
	if !l.gap.wants(l.tier) {
		return false, nil
	}

	l.mu.Lock()
	promised := len(l.acquiring) > 0
	l.mu.Unlock()

	// ITS OWN WORK COMES FIRST, and the runner started for that is as good.
	if owes || promised || l.isDraining() || l.isQuiesced() || !l.order.mayBuy(l.tier, admission) ||
		(l.backgroundLaunches && l.launchRoom() == 0) {
		l.gap.declines(l.tier)

		return false, nil
	}

	if err := l.backPoolSlot(ctx); err != nil {
		l.gap.declines(l.tier)

		return false, err
	}

	lease, job, err := l.assignPoolSlot(ctx)
	if err != nil || lease == nil {
		l.gap.declines(l.tier)

		return false, err
	}

	l.gap.buys(l.tier, lease.ID)

	return true, l.launchPool(ctx, []poolLaunch{{lease: lease, job: job}})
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
		for i := range byTarget[path] {
			s.gaps[byTarget[path][i].Label] = r
		}

		if served != nil && !served[path] {
			r.settle()

			continue
		}

		run("release of jobs stalled at "+path, func(ctx context.Context) {
			r.run(ctx)
			<-ctx.Done()
		})
	}
}

// servedTargets is the targets this deployment recorded a scale set for before this start, or
// nil when that could not be read, which rules out none.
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
		served[records[i].Target] = true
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
