package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// GoldenCopier is how a golden is put on a host ahead of need (Computes.EnsureGolden): published
// where it was captured, fetched elsewhere in the same store.
type GoldenCopier interface {
	EnsureGolden(ctx context.Context, node string, g workspace.Golden) (bool, error)
}

// RunnerGoldens keeps each tier that starts from a snapshot (#939) a published golden of the
// tier's image and shape: built where none is, its build never asked again while one is building,
// and after one failed or was refused only once a wait has passed, doubling with each failure in a
// row; the goldens it replaced retired once a newer one of the tier is published, and every runner
// golden no tier that starts from a snapshot owns retired too; and a copy of the newest on every
// host the tier could be placed on that can fetch it, ahead of any launch that would restore it. A
// loop of its own on the controller alone, built only by internal/app.
//
// IT READS WHAT IS PUBLISHED OR UNSETTLED, never a bounded history of every golden, so a tier's
// golden is never lost behind newer ones of other kinds; a build it asked is followed by its id.
//
// NOTHING HERE STARTS A RUNNER: a launch names a golden only where its host holds a copy (#939's
// step 2b), and a tier whose golden is not yet built starts its runners cold.
type RunnerGoldens struct {
	alloc  *alloc.Allocator
	tiers  []config.Tier
	copier GoldenCopier
	log    *slog.Logger
	now    func() time.Time
	every  time.Duration

	// asked is the golden this process last asked built for each tier, followed until it is
	// published or failed; failures is how many in a row failed or were refused, and waitUntil when
	// the tier's golden is asked again. A restart forgets them, which asks again at most once.
	asked     map[string]string
	failures  map[string]int
	waitUntil map[string]time.Time
	// storage holds a tier's build the deployment's storage limit refused until room is freed (#516 stage 4c).
	storage *storageHolds

	// stale is what nodes reported of the goldens their launches named, and staleUntil when a tier's
	// stale golden may next be replaced: hosts on different generations each call another golden
	// stale, so a rebuild on their word is bounded, and a restart forgets it, which asks again at most
	// once.
	stale      *StaleRunnerGoldens
	staleUntil map[string]time.Time
}

// StaleRunnerGoldens is the runner goldens a launch named that their node reported stale (#939): the
// plane writes the golden it named, never what a node said it was, and the runner-goldens loop reads
// and forgets them. Kept in memory: a report lost to a restart is made again by the next launch.
type StaleRunnerGoldens struct {
	mu  sync.Mutex
	ids map[string]bool
}

// NewStaleRunnerGoldens is an empty set of reports.
func NewStaleRunnerGoldens() *StaleRunnerGoldens {
	return &StaleRunnerGoldens{ids: map[string]bool{}}
}

// Report records that a launch's node refused golden as stale.
func (s *StaleRunnerGoldens) Report(golden string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.ids[golden] = true
}

// Reported says whether golden was reported stale and is still published.
func (s *StaleRunnerGoldens) Reported(golden string) bool {
	if s == nil {
		return false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.ids[golden]
}

// keep forgets every report but those of published, so the set holds no more than the goldens
// published.
func (s *StaleRunnerGoldens) keep(published []workspace.Golden) {
	if s == nil {
		return
	}

	live := make(map[string]bool, len(published))
	for i := range published {
		live[published[i].ID] = true
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for id := range s.ids {
		if !live[id] {
			delete(s.ids, id)
		}
	}
}

// RunnerGoldenOption configures RunnerGoldens.
type RunnerGoldenOption func(*RunnerGoldens)

// WithRunnerGoldenClock sets the clock a wait is read on.
func WithRunnerGoldenClock(now func() time.Time) RunnerGoldenOption {
	return func(r *RunnerGoldens) { r.now = now }
}

// WithStaleRunnerGoldens gives the loop what nodes reported stale: a tier's current golden among them is
// built again, at most once every runnerStaleEvery, and after a replacement that failed only once its
// wait has passed too.
func WithStaleRunnerGoldens(s *StaleRunnerGoldens) RunnerGoldenOption {
	return func(r *RunnerGoldens) { r.stale = s }
}

// WithRunnerGoldenInterval sets how often the loop passes.
func WithRunnerGoldenInterval(d time.Duration) RunnerGoldenOption {
	return func(r *RunnerGoldens) { r.every = d }
}

// runnerGoldenTick is how often the loop passes; runnerRetryAfter how long a tier waits after its
// golden's first failure, refusal or a build no host had room for, doubled with each failure in a
// row up to runnerRetryMost.
const (
	runnerGoldenTick = time.Minute
	runnerRetryAfter = 30 * time.Minute
	runnerRetryMost  = 8 * time.Hour

	// runnerStaleEvery is the least time between two builds a tier's stale goldens ask: a guest image
	// is published about weekly, and hosts on different generations would otherwise rebuild for good.
	runnerStaleEvery = 6 * time.Hour
)

// NewRunnerGoldens is the loop over the ledger a for tiers, keeping a golden for each that starts
// from a snapshot and retiring every runner golden none of them owns, putting copies on hosts through
// copier.
func NewRunnerGoldens(a *alloc.Allocator, tiers []config.Tier, copier GoldenCopier, log *slog.Logger,
	opts ...RunnerGoldenOption,
) (*RunnerGoldens, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	var forking []config.Tier

	for i := range tiers {
		if tiers[i].Forks() {
			forking = append(forking, tiers[i])
		}
	}

	r := &RunnerGoldens{alloc: a, tiers: forking, copier: copier, log: log, now: time.Now, every: runnerGoldenTick,
		asked: map[string]string{}, failures: map[string]int{}, waitUntil: map[string]time.Time{},
		staleUntil: map[string]time.Time{}, storage: newStorageHolds()}
	for _, opt := range opts {
		opt(r)
	}

	if r.alloc == nil || r.copier == nil || r.every <= 0 {
		return nil, errors.New("workspacectl: runner goldens need the ledger and a way to copy a golden")
	}

	return r, nil
}

// Run passes until ctx ends; a pass that fails is logged and the next one carries on.
func (r *RunnerGoldens) Run(ctx context.Context) {
	ticker := time.NewTicker(r.every)
	defer ticker.Stop()

	for {
		if err := r.Pass(ctx); err != nil && ctx.Err() == nil {
			r.log.Warn("a runner golden pass did not finish; the next one carries on", "error", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// goldensView is what one pass reads: every published and every unsettled golden, and each
// placeable host's store, read once.
type goldensView struct {
	published []workspace.Golden
	unsettled []workspace.Golden
	stores    map[string]string
}

// Pass retires every runner golden no forking tier owns, then keeps each forking tier's, a tier's
// failure said and the next tier kept regardless.
func (r *RunnerGoldens) Pass(ctx context.Context) error {
	var (
		view goldensView
		err  error
	)

	if view.published, err = r.alloc.PublishedGoldens(ctx); err != nil {
		return fmt.Errorf("read the published goldens: %w", err)
	}

	if view.unsettled, err = r.alloc.UnsettledGoldens(ctx); err != nil {
		return fmt.Errorf("read the goldens still settling: %w", err)
	}

	nodes, err := r.alloc.WorkspaceNodes(ctx)
	if err != nil {
		return fmt.Errorf("read the hosts: %w", err)
	}

	view.stores = make(map[string]string, len(nodes))

	for _, n := range nodes {
		view.stores[n.Name] = n.Store
	}

	r.stale.keep(view.published)

	errs := r.retireOrphans(ctx, view.published)

	for i := range r.tiers {
		if err := r.keep(ctx, &r.tiers[i], view); err != nil {
			errs = append(errs, fmt.Errorf("tier %s: %w", r.tiers[i].Label, err))
		}
	}

	return errors.Join(errs...)
}

// retireOrphans retires every published runner golden whose tier no longer starts from a snapshot,
// was renamed or is gone: nothing would ever restore it, and its copies hold every host it is on.
func (r *RunnerGoldens) retireOrphans(ctx context.Context, published []workspace.Golden) []error {
	owned := make(map[string]bool, len(r.tiers))
	for i := range r.tiers {
		owned[workspace.RunnerScope(r.tiers[i].Label)] = true
	}

	var errs []error

	for i := range published {
		g := &published[i]
		if g.Kind != workspace.GoldenRunner || owned[g.Scope] {
			continue
		}

		if err := r.alloc.RetireGolden(ctx, g.ID); err != nil {
			errs = append(errs, fmt.Errorf("retire golden %s, which no tier starts from: %w", g.ID, err))

			continue
		}

		r.log.Info("retired a runner golden no tier that starts from a snapshot owns", "golden", g.ID,
			"scope", g.Scope)
	}

	return errs
}

// keep is one tier's pass.
func (r *RunnerGoldens) keep(ctx context.Context, t *config.Tier, view goldensView) error {
	scope := workspace.RunnerScope(t.Label)
	image := t.ImageFor(config.ProviderFirecracker)

	own := func(g *workspace.Golden) bool { return alloc.RunnerGoldenOf(t, g) }

	// THE NEWEST PUBLISHED OF ITS OWN, published goldens read oldest first.
	var current *workspace.Golden

	for i := range view.published {
		if own(&view.published[i]) {
			current = &view.published[i]
		}
	}

	var pending bool

	for i := range view.unsettled {
		if g := &view.unsettled[i]; own(g) && (g.State == workspace.GoldenBuilding ||
			g.State == workspace.GoldenPublishing) {
			pending = true
		}
	}

	if err := r.follow(ctx, t); err != nil {
		return err
	}

	var errs []error

	if current != nil {
		// THE ONES IT REPLACED: a launch names only the newest. One that cannot be retired now is said,
		// and the tier's copies are kept regardless.
		for i := range view.published {
			g := &view.published[i]
			if g.Kind != workspace.GoldenRunner || g.Scope != scope || g.ID == current.ID {
				continue
			}

			if err := r.alloc.RetireGolden(ctx, g.ID); err != nil {
				errs = append(errs, fmt.Errorf("retire golden %s: %w", g.ID, err))

				continue
			}

			r.log.Info("retired a tier's runner golden a newer one replaced", "tier", t.Label, "golden", g.ID)
		}

		r.copy(ctx, t, current, view.stores)
	}

	// A CURRENT GOLDEN A NODE REPORTED STALE, OR ONE NO HOST OF ITS TIER CAN RESTORE ANY MORE, IS REPLACED,
	// no oftener than runnerStaleEvery a tier, and after a replacement that failed only once the failure's
	// wait has passed; it is restored meanwhile where it still can be, and retired once its successor is
	// published.
	unrestorable := current != nil && r.unrestorable(ctx, t, current)
	stale := current != nil && (r.stale.Reported(current.ID) || unrestorable) && !r.now().Before(r.staleUntil[t.Label])

	if (current != nil && !stale) || pending || r.now().Before(r.waitUntil[t.Label]) {
		return errors.Join(errs...)
	}

	// REFUSED FOR STORAGE, ASKED AGAIN ONLY ONCE ROOM IS FREED (#516 stage 4c).
	if held, err := r.storage.holds(ctx, r.alloc, t.Label, "", r.now()); held || err != nil {
		return errors.Join(append(errs, err)...)
	}

	g, _, err := r.alloc.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Kind: workspace.GoldenRunner, Tier: t.Label, Image: image, VCPU: t.VCPU, Memory: t.Memory, Disk: t.Disk,
		RequestedBy: "billet: tier " + t.Label + " starts from a snapshot",
	})

	switch {
	case err == nil:
		r.asked[t.Label] = g.ID

		if stale {
			r.staleUntil[t.Label] = r.now().Add(runnerStaleEvery)
		}

		r.log.Info("asked a tier's runner golden's build", "tier", t.Label, "golden", g.ID, "node", g.Node,
			"replacing_stale", stale, "no_host_restores_it", unrestorable)
	case errors.Is(err, alloc.ErrNoCapacity), errors.Is(err, alloc.ErrAdmissionSealed):
		// NO ROOM, OR A DEPLOYMENT SEALED FOR A DRAIN: asked again after the wait, which no failure grows.
		r.waitUntil[t.Label] = r.now().Add(runnerRetryAfter)

		r.log.Info("a tier's runner golden's build waits; its runners start cold meanwhile", "tier", t.Label,
			"error", err, "retry_at", r.waitUntil[t.Label])
	case refusedForStorage(err):
		// NOT ASKED AGAIN EVERY PASS: nothing is freed by asking (#516 stage 4c).
		r.log.Warn("a tier's runner golden's build waits for storage; it is asked again once room is freed; its "+
			"runners start cold meanwhile", "tier", t.Label, "reason", err)

		if herr := r.storage.hold(ctx, r.alloc, t.Label, "", r.now().Add(runnerRetryMost)); herr != nil {
			errs = append(errs, herr)
		}
	case errors.Is(err, alloc.ErrWorkspaceRefused):
		r.failed(t, "its build was refused", err.Error())
	default:
		errs = append(errs, fmt.Errorf("ask its golden's build: %w", err))
	}

	return errors.Join(errs...)
}

// follow reads the build this process last asked for t: published, the tier's failures are over;
// failed, it waits; still building, nothing.
func (r *RunnerGoldens) follow(ctx context.Context, t *config.Tier) error {
	id := r.asked[t.Label]
	if id == "" {
		return nil
	}

	g, err := r.alloc.Golden(ctx, id)
	if err != nil {
		return fmt.Errorf("read the golden asked, %s: %w", id, err)
	}

	switch g.State {
	case workspace.GoldenBuilding, workspace.GoldenPublishing:
		return nil
	case workspace.GoldenFailed:
		delete(r.asked, t.Label)
		r.failed(t, "its golden failed to build", g.Detail)

		// A REPLACEMENT THAT FAILED IS ASKED AGAIN AFTER THE FAILURE'S WAIT, not the stale bound's, which
		// holds back only replacements that were built.
		delete(r.staleUntil, t.Label)
	default:
		delete(r.asked, t.Label)
		r.failures[t.Label] = 0
	}

	return nil
}

// failed counts one more failure of t's golden in a row, and waits runnerRetryAfter doubled with each
// one before it, at most runnerRetryMost, saying so.
func (r *RunnerGoldens) failed(t *config.Tier, what, detail string) {
	r.failures[t.Label]++

	wait := runnerRetryAfter
	for range r.failures[t.Label] - 1 {
		if wait *= 2; wait >= runnerRetryMost {
			wait = runnerRetryMost

			break
		}
	}

	r.waitUntil[t.Label] = r.now().Add(wait)

	r.log.Warn("a tier's runner golden is asked again later, since "+what+"; its runners start cold meanwhile",
		"tier", t.Label, "detail", detail, "failures", r.failures[t.Label], "retry_at", r.waitUntil[t.Label])
}

// copy puts the tier's golden on every host the tier could be placed on now that can hold it: its
// builder's, or one in its store once it is shared there. A host it cannot be put on is said and asked
// again next pass; its runners start cold there meanwhile.
func (r *RunnerGoldens) copy(ctx context.Context, t *config.Tier, g *workspace.Golden, stores map[string]string) {
	nodes, err := r.alloc.TierNodes(ctx, *t)
	if err != nil {
		r.log.Warn("could not read which hosts a tier runs on, so its golden is copied to none this pass",
			"tier", t.Label, "error", err)

		return
	}

	for _, node := range nodes {
		if node != g.Node && (!g.Shared || stores[node] != g.StoreID) {
			continue
		}

		if _, err := r.copier.EnsureGolden(ctx, node, *g); err != nil {
			r.log.Warn("a tier's runner golden could not be put on a host it runs on, whose runners start cold "+
				"there meanwhile", "tier", t.Label, "golden", g.ID, "node", node, "error", err)
		}
	}
}

// unrestorable says whether no host of t can restore g any more (#939), as when its builder's host booted
// another kernel since its capture: a launch names it nowhere then, so its tier boots cold until it is built
// again. Judged on the tier's hosts holding a present copy of it, the only ones a launch is ever named it on,
// and only on proof: every one of them has a fingerprint for it recorded under its current registration, and
// each is another than its own, as alloc.goldenStale judges a repository's golden (#1678). One whose
// fingerprint is not recorded yet (a node restarted and not yet asked again) is could-not-tell, which keeps
// it, as does a read that failed and a tier none of whose hosts holds a copy, unless every host that holds one is
// proved never to be the tier's again (#2426).
// Read in one snapshot, so a host registered again meanwhile is never judged by two registrations (#2397).
func (r *RunnerGoldens) unrestorable(ctx context.Context, t *config.Tier, g *workspace.Golden) bool {
	now, hosts, off, err := r.alloc.GoldenHosts(ctx, *t, g.ID)

	return err == nil && replacementMends(&now, hosts, off)
}

// replacementMends says whether none of hosts restores g and a replacement would be restored by one (#2397).
//
// A holder on another store than g's restores it no more, its launches delivered without it, nor does one of another
// fingerprint; one that names no store, or whose fingerprint is not recorded, is could-not-tell and keeps g. A holder
// below g's wire (nodeapi.RunnerGoldenWire), too small for one of the tier's runners, or that said it starts every
// runner cold (#2498), restores neither g nor what replaces it, whatever else is recorded of it:
// where that is all that holds g, a replacement mends only where a host at the wire could build one and g never
// reaches it, being in another store or unshared. So does one where every holder is gone from the tier for good, as
// when the tier was moved to another store (#2426): a holder only away may restore it again, and keeps it, or a tier
// of two stores would swap its one golden between them at each restart.
func replacementMends(g *workspace.Golden, hosts []alloc.GoldenHost, off alloc.GoldenHoldersOff) bool {
	var mended, reachable, builder bool

	held := off.Gone

	for i := range hosts {
		h := &hosts[i]
		present := h.Copy == workspace.CopyPresent

		if !h.Fits || h.Cold || h.Wire < nodeapi.RunnerGoldenWire(g.RootDisk) {
			held = held || present

			continue
		}

		another := h.Store != "" && h.Store != g.StoreID
		rekeyed := h.Fingerprint != "" && h.Fingerprint != g.Evidence.Fingerprint

		switch {
		case present && !another && !rekeyed:
			return false
		case present:
			mended = true
		case !another && !rekeyed && g.Shared:
			// ONE THE GOLDEN IS STILL TO BE COPIED TO, or that names no store.
			reachable = true
		case h.Builds && h.Store != "":
			builder = true
		}
	}

	return mended || (held && !off.Away && builder && !reachable)
}

// RunnerGoldenFor is what a launch of a tier's runner on a host names as its golden (#939): the newest
// published runner golden of the tier's own, of the shape the launch's lease escrowed (the shape its
// node starts, which a tier edited since may not be), where the ledger records the host holding a
// present copy of it and, under its current registration, a fingerprint for it that is the golden's,
// as a workspace is placed (#508). None, for a tier that starts cold, or where the host holds no copy
// or its fingerprint is unknown or another, boots the runner cold; a read that failed is returned, and
// its launch boots cold too, since a cold start is always safe. With it, the store the golden is in, which the
// plane holds the process that takes the launch to (#2397): these reads are of whatever was registered then.
func RunnerGoldenFor(a *alloc.Allocator) func(ctx context.Context, t config.Tier, node string, vcpu int,
	memory config.ByteSize) (*nodeapi.RunnerGolden, string, error) {
	return func(ctx context.Context, t config.Tier, node string, vcpu int, memory config.ByteSize) (
		*nodeapi.RunnerGolden, string, error,
	) {
		if !t.Forks() {
			return nil, "", nil
		}

		// THE LEASE'S SHAPE, which the node restores the golden at and the golden must have been
		// captured at.
		t.VCPU, t.Memory = vcpu, memory

		published, err := a.PublishedGoldens(ctx)
		if err != nil {
			return nil, "", err
		}

		// THE NEWEST OF ITS OWN, published goldens read oldest first; only it, since the loop retires
		// those it replaced and a host's copy of one of them may be going.
		var current *workspace.Golden

		for i := range published {
			if alloc.RunnerGoldenOf(&t, &published[i]) {
				current = &published[i]
			}
		}

		if current == nil {
			return nil, "", nil
		}

		copies, err := a.GoldenCopies(ctx, current.ID)
		if err != nil {
			return nil, "", err
		}

		if copies[node] != workspace.CopyPresent {
			return nil, "", nil
		}

		// A HOST THAT STARTS EVERY RUNNER COLD REFUSES IT (#2498): a copy may be there from before it said so.
		cold, err := a.StartsRunnersCold(ctx, node)
		if err != nil || cold {
			return nil, "", err
		}

		fingerprints, err := a.NodeFingerprints(ctx, current.FingerprintKey())
		if err != nil {
			return nil, "", err
		}

		if f, ok := fingerprints[node]; !ok || f != current.Evidence.Fingerprint {
			return nil, "", nil
		}

		return &nodeapi.RunnerGolden{ID: current.ID, Snapshot: current.Snapshot, Evidence: *goldenEvidence(*current)},
			current.StoreID, nil
	}
}
