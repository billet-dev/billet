package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/workspace"
)

// RebuildAccess is what a golden's rebuild asks of GitHub (#1588): what a build is admitted
// with, and what changed on a repository's default branch since its golden's commit.
type RebuildAccess interface {
	WriteAccess
	// ChangesSince reads repository's default branch by repositoryID, on etag: GitHub's word
	// that the head is unchanged, or its head and the files changed from base to it, Truncated
	// where that cannot be all of them; anything else could-not-tell or a refusal.
	ChangesSince(ctx context.Context, repository string, repositoryID int64, base, etag string) (
		github.HeadChanges, error)
}

// Rebuilds rebuilds a repository's golden when its default branch changes what the golden was
// built from, or on its cadence (#1588), as its declaration opts in to and
// server.workspaces.goldens allows; a loop of its own on the controller alone, built only by
// internal/app.
//
// IT DECIDES FROM WHAT IS PROVED: a change GitHub listed, a comparison GitHub could not list
// whole, or a cadence passed. A poll that could not tell owes nothing and asks again next
// time; a rebuild is asked once, recorded with its golden (alloc.RequestGoldenRebuild); it is
// built with what its repository's newest golden was built with, and refused, never adjusted,
// when that is no longer admitted; and the golden it replaced is retired only once it is
// published and newest.
type Rebuilds struct {
	alloc  *alloc.Allocator
	cfg    *config.WorkspacesConfig
	access RebuildAccess
	log    *slog.Logger
	now    func() time.Time
	every  time.Duration

	// polled is when each repository was last asked, by GitHub's id, in this process: a
	// restart asks each again at once. tags is GitHub's tag for each golden's last comparison
	// with the head, by the golden's id, in this process, so a tag is sent only for the very
	// comparison it was given for (#519): another size's golden at the same commit was never
	// compared with it, and its staleness is not what that answer said.
	polled map[int64]time.Time
	tags   map[int64]map[string]headTag
	// turnAt is, for each repository, when each of its watched sizes was last compared, by its
	// shape (shapeKey), in this process (#519): a pass compares the size that waited longest for
	// its turn, so every size is compared in turn however the head moves or a comparison fails,
	// a size's turn carried across its rebuild's new golden; the records are pruned to the sizes
	// watched now.
	turnAt map[int64]map[string]time.Time
	// cadenceAt is, for each repository, when each size's cadence was last owed, by its shape, in
	// this process (#519): a cadence counts from it too, whatever became of the rebuild (a failure,
	// or a dropped size's rebuild built as another), so sizes whose rebuilds keep failing never take
	// turns ahead of a size that has had none.
	cadenceAt map[int64]map[string]time.Time
	// waitUntil is when a repository's owed rebuild is asked again, in this process, after
	// GitHub could not tell or no room was found: an ask costs GitHub's reads, so one that
	// waits waits a poll, never every tick.
	waitUntil map[int64]time.Time
	// capSaid is when a repository's owed rebuild was last said to wait for the cap, so a cap
	// held by a build that never ends is said once a poll, never silently.
	capSaid map[int64]time.Time
	// requestWaits is when a pre-approved request is approved again, by its id, after GitHub
	// could not tell or no host had room (#1588).
	requestWaits map[string]time.Time
	// unrestorableWaits is when a golden no host can restore is asked its rebuild again, by its id,
	// after GitHub could not tell, no host had room, the cap was spent or it was refused (#1928).
	unrestorableWaits map[string]time.Time
	// storage holds an owed rebuild, a pre-approved request or an unrestorable golden's rebuild the
	// deployment's storage limit refused until room is freed or it is owed anew (#516 stage 4c).
	storage *storageHolds
}

// RebuildOption configures Rebuilds.
type RebuildOption func(*Rebuilds)

// WithRebuildClock sets the clock a rebuild's poll, cadence and interval are read on.
func WithRebuildClock(now func() time.Time) RebuildOption { return func(r *Rebuilds) { r.now = now } }

// WithRebuildInterval sets how often the loop looks at what is owed; a repository is asked of
// GitHub only once its poll interval has passed, whatever this is.
func WithRebuildInterval(d time.Duration) RebuildOption { return func(r *Rebuilds) { r.every = d } }

// WithRebuildAccess replaces what a rebuild asks GitHub through: a harness's own, the same
// it gives its workspace controller.
func WithRebuildAccess(access RebuildAccess) RebuildOption {
	return func(r *Rebuilds) { r.access = access }
}

// NewRebuilds is the rebuild loop over the ledger a, configured by cfg and asking GitHub
// through access.
func NewRebuilds(a *alloc.Allocator, cfg *config.WorkspacesConfig, access RebuildAccess, log *slog.Logger,
	opts ...RebuildOption,
) (*Rebuilds, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	r := &Rebuilds{alloc: a, cfg: cfg, access: access, log: log, now: time.Now, every: rebuildTick,
		polled: map[int64]time.Time{}, tags: map[int64]map[string]headTag{}, waitUntil: map[int64]time.Time{},
		turnAt:    map[int64]map[string]time.Time{},
		cadenceAt: map[int64]map[string]time.Time{},
		capSaid:   map[int64]time.Time{}, requestWaits: map[string]time.Time{},
		unrestorableWaits: map[string]time.Time{}, storage: newStorageHolds()}
	for _, opt := range opts {
		opt(r)
	}

	if r.alloc == nil || r.cfg == nil || r.access == nil || r.every <= 0 {
		return nil, errors.New("workspacectl: rebuilds need the ledger, server.workspaces and GitHub")
	}

	return r, nil
}

// rebuildTick is how often the loop looks at what is owed; a repository is asked of GitHub
// only once its poll interval has passed.
const rebuildTick = 30 * time.Second

// Run passes until ctx ends; a pass that fails is logged and the next one carries on.
func (r *Rebuilds) Run(ctx context.Context) {
	ticker := time.NewTicker(r.every)
	defer ticker.Stop()

	for {
		if err := r.Pass(ctx); err != nil && ctx.Err() == nil {
			r.log.Warn("a golden rebuild pass did not finish; the next one carries on", "error", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// watched is one repository whose newest golden was built from a declaration.
type watched struct {
	newest workspace.Golden
	// starting is every golden of the repository a create could start from (#519), one a size,
	// which a rebuild of a size its declaration dropped takes its new size's image and network from.
	starting []workspace.Golden
	// own is every published golden of the repository, by which a size rebuilt as another finds
	// that size's newest, a size its declaration dropped and took back among them.
	own     *ownGoldens
	rebuild goldenspec.Rebuild
	// optedIn says the newest golden's declaration said rebuild; one that did not is still
	// watched for the declaration itself, which may opt in.
	optedIn bool
}

// Pass settles every rebuild that ended, then, where rebuilds are on, asks each watched
// repository's default branch once its poll is due, owes a rebuild where it is stale, and
// asks what is owed.
func (r *Rebuilds) Pass(ctx context.Context) error {
	var errs []error

	rows, err := r.alloc.GoldenRebuilds(ctx)
	if err != nil {
		return err
	}

	// WHAT ENDED IS SETTLED WHATEVER THE POLICY SAYS NOW: a rebuild asked before it was
	// turned off still publishes or fails, and its row says which.
	for i := range rows {
		if rows[i].BuildingGolden != "" {
			errs = append(errs, r.settle(ctx, rows[i].RepositoryID))
		}
	}

	settings := r.cfg.GoldenSettings()

	// REQUESTS FOR A FIRST GOLDEN ARE SETTLED, AND PRE-APPROVED ONES APPROVED, whatever
	// rebuilds are: a pre-approval is the operator's standing consent of its own. AND A GOLDEN NO HOST
	// CAN RESTORE ANY MORE IS REBUILT, whatever rebuilds are (#1928): it is what an operator already
	// built, and no workspace of it is placed until it is.
	errs = append(errs, r.requests(ctx, settings), r.unrestorable(ctx, settings))

	if !settings.Rebuild {
		return errors.Join(errs...)
	}

	repositories, err := r.watched(ctx)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}

	r.pruneTurns(repositories)

	for _, id := range slices.Sorted(maps.Keys(repositories)) {
		if err := ctx.Err(); err != nil {
			return err
		}

		errs = append(errs, r.repository(ctx, settings, repositories[id]))
	}

	return errors.Join(errs...)
}

// watched is each repository with a golden a create could start from that was built from a
// declaration, by GitHub's id, and each such golden of it, the one published longest ago first:
// where its repository declares sizes (#519), one a size, else the newest, as a create reads it. A
// pass works on one of them (choose), so a repository is asked GitHub once a poll whatever its sizes.
func (r *Rebuilds) watched(ctx context.Context) (map[int64][]watched, error) {
	published, err := r.alloc.PublishedGoldens(ctx)
	if err != nil {
		return nil, err
	}

	newest := map[int64]*ownGoldens{}

	for i := range published {
		g := &published[i]
		if g.Kind != workspace.GoldenRepository || g.RepositoryID <= 0 {
			continue
		}

		if newest[g.RepositoryID] == nil {
			newest[g.RepositoryID] = &ownGoldens{}
		}

		if err := newest[g.RepositoryID].offer(g); err != nil {
			return nil, err
		}
	}

	out := map[int64][]watched{}

	for id, own := range newest {
		starting, err := byPublication(own)
		if err != nil {
			return nil, err
		}

		// ONLY A GOLDEN BUILT FROM A DECLARATION AT A COMMIT IS COMPARED: one of its image alone, a
		// size an older golden still holds, is passed over, never the repository's other sizes with it.
		for i := range starting {
			g := starting[i]
			if g.Application == "" || !commitOf(g.ApplicationCommit) {
				continue
			}

			w := watched{newest: g, starting: starting, own: own, rebuild: goldenspec.Rebuild{WhenChanged: []string{}}}

			if g.Rebuild != "" {
				rebuild, err := goldenspec.DecodeRebuild([]byte(g.Rebuild))
				if err != nil {
					r.log.Warn("a golden's recorded rebuild does not read; its repository is watched for its "+
						"declaration alone", "golden", g.ID, "error", err)
				} else {
					w.rebuild, w.optedIn = rebuild, true
				}
			}

			out[id] = append(out[id], w)
		}
	}

	return out, nil
}

// choose is the one of a repository's watched goldens a pass works on (#519): the one its owed
// rebuild was owed against while it is one of them, so an owed rebuild is asked as it was owed; else,
// of those not built at the head last read, the one whose turn was longest ago (turns, by golden id;
// never compared first, two never compared the one published longest ago), so every size is
// compared in turn and none holds another back; else the one published longest ago, whose cadence
// comes first.
func choose(candidates []watched, row workspace.GoldenRebuild, turns map[string]time.Time) watched {
	if row.QueuedCommit != "" {
		for i := range candidates {
			if candidates[i].newest.ID == row.QueuedAgainst {
				return candidates[i]
			}
		}
	}

	pick := -1

	for i := range candidates {
		g := &candidates[i].newest
		if row.Head != "" && g.ApplicationCommit == row.Head {
			continue
		}

		if pick < 0 || turns[shapeKey(*g)].Before(turns[shapeKey(candidates[pick].newest)]) {
			pick = i
		}
	}

	if pick >= 0 {
		return candidates[pick]
	}

	return candidates[0]
}

// rebuildOfShape is the build of builds of vcpu and memory, or the first where none is.
func rebuildOfShape(builds []alloc.GoldenBuildRequest, vcpu int, memory config.ByteSize) alloc.GoldenBuildRequest {
	for i := range builds {
		if builds[i].VCPU == vcpu && builds[i].Memory == memory {
			return builds[i]
		}
	}

	return builds[0]
}

// byPublication is every golden of own a create could start from (#519), the one published longest ago
// first, two published at once in the order they were offered. A time that does not read is the
// ledger's fault, and an error.
func byPublication(own *ownGoldens) ([]workspace.Golden, error) {
	starting, err := own.starting()
	if err != nil {
		return nil, err
	}

	at := make(map[string]time.Time, len(starting))

	for i := range starting {
		g := &starting[i]

		when, err := time.Parse(time.RFC3339Nano, g.PublishedAt)
		if err != nil {
			return nil, fmt.Errorf("workspacectl: golden %s's publication time %q: %w", g.ID, g.PublishedAt, err)
		}

		at[g.ID] = when
	}

	slices.SortStableFunc(starting, func(x, y workspace.Golden) int { return at[x.ID].Compare(at[y.ID]) })

	return starting, nil
}

// repository polls one repository when due, owes it what is stale, and asks what it owes.
func (r *Rebuilds) repository(ctx context.Context, settings config.GoldenSettings, candidates []watched) error {
	id := candidates[0].newest.RepositoryID

	row, _, err := r.alloc.GoldenRebuildOf(ctx, id)
	if err != nil {
		return err
	}

	w := choose(candidates, row, r.turnAt[id])

	// WHILE ONE BUILDS NOTHING IS DECIDED: its golden, once published, is the newest a later
	// change is compared with, so a change it already holds is never owed again.
	if row.BuildingGolden != "" {
		return nil
	}

	now := r.now()

	if last, ok := r.polled[id]; !ok || now.Sub(last) >= settings.Poll {
		r.polled[id] = now

		if r.turnAt[id] == nil {
			r.turnAt[id] = map[string]time.Time{}
		}

		r.turnAt[id][shapeKey(w.newest)] = now

		if err := r.poll(ctx, w, row); err != nil {
			return err
		}

		if row, _, err = r.alloc.GoldenRebuildOf(ctx, id); err != nil {
			return err
		}
	}

	// EVERY SIZE'S CADENCE, whatever the turn compared, until one is owed (#519): a size whose
	// comparison keeps failing never holds another size's cadence back.
	for i := range candidates {
		if row.QueuedCommit != "" {
			break
		}

		if err := r.cadence(ctx, candidates[i], row, now); err != nil {
			return err
		}

		if row, _, err = r.alloc.GoldenRebuildOf(ctx, id); err != nil {
			return err
		}
	}

	// WHAT IS OWED IS ASKED AGAINST THE GOLDEN IT WAS OWED AGAINST.
	w = choose(candidates, row, r.turnAt[id])

	return r.ask(ctx, settings, w, row, now)
}

// shapeKey is the size a golden is, by its shape, which its rebuild's new golden keeps.
func shapeKey(g workspace.Golden) string {
	return fmt.Sprintf("%d/%d", g.VCPU, int64(g.Memory))
}

// poll asks the default branch what changed since the newest golden's commit, owes a rebuild
// where a change it watches is listed or the list cannot be whole, and records the head read
// only after that, so a pass that stops between the two compares again.
func (r *Rebuilds) poll(ctx context.Context, w watched, row workspace.GoldenRebuild) error {
	g := w.newest

	// A TAG IS ONLY WORTH SENDING FOR THE COMMIT IT WAS COMPARED WITH: a head unchanged since
	// a comparison with another golden's commit says nothing of this one's, so a newer golden,
	// or a process that never compared, asks plainly and compares again.
	last := r.tags[g.RepositoryID][g.ID]
	etag := last.etag

	changes, err := r.access.ChangesSince(ctx, g.Scope, g.RepositoryID, g.ApplicationCommit, etag)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// COULD-NOT-TELL OWES NOTHING: the head kept is the one last read, and the next poll
		// asks again. A name that now names another repository is GitHub's answer, said as one,
		// and owes nothing either: the golden is another repository's.
		detail := "could not tell what changed: " + err.Error()
		if errors.Is(err, github.ErrRepositoryMoved) {
			detail = "its name now names another repository: " + err.Error()
		}
		if detail != row.PollDetail {
			return r.alloc.RecordGoldenPoll(ctx, g.RepositoryID, g.Scope, row.Head, row.HeadETag, detail)
		}

		return nil
	}

	// UNCHANGED SINCE THIS GOLDEN'S LAST COMPARISON, whose head the row records again where another
	// size's comparison recorded another since (#519): a branch rewound to it is said as it is.
	if changes.NotModified {
		if last.head != row.Head || row.PollDetail != "" {
			return r.alloc.RecordGoldenPoll(ctx, g.RepositoryID, g.Scope, last.head, last.etag, "")
		}

		return nil
	}

	// A STALE COMPARISON THE ROW DID NOT TAKE (a hold on a failed head, say) keeps no tag, so it is
	// compared again, plainly, and owed once the row takes it.
	keep := true

	if reason, stale := staleBy(w, changes); stale {
		queued, err := r.alloc.QueueGoldenRebuild(ctx, g.RepositoryID, g.Scope, changes.Head, reason, g.ID)
		if err != nil {
			return err
		}

		keep = queued

		if queued && row.QueuedCommit != changes.Head {
			r.log.Info("a golden is owed a rebuild", "repository", g.Scope, "head", changes.Head,
				"reason", reason, "why", changes.TruncatedWhy, "golden", g.ID)
		}
	}

	if changes.Head != row.Head || changes.ETag != row.HeadETag || row.PollDetail != "" {
		if err := r.alloc.RecordGoldenPoll(ctx, g.RepositoryID, g.Scope, changes.Head, changes.ETag,
			""); err != nil {
			return err
		}
	}

	if r.tags[g.RepositoryID] == nil {
		r.tags[g.RepositoryID] = map[string]headTag{}
	}

	if keep {
		r.tags[g.RepositoryID][g.ID] = headTag{etag: changes.ETag, head: changes.Head}
	} else {
		delete(r.tags[g.RepositoryID], g.ID)
	}

	return nil
}

// headTag is GitHub's tag for a golden's comparison with the head, and that head.
type headTag struct {
	etag, head string
}

// pruneTurns forgets the turns of every size, and the tags of every golden, no longer watched, and of
// every repository no longer watched, so the records hold what a pass could choose and nothing more.
func (r *Rebuilds) pruneTurns(repositories map[int64][]watched) {
	for id, turns := range r.turnAt {
		candidates, ok := repositories[id]
		if !ok {
			delete(r.turnAt, id)

			continue
		}

		for shape := range turns {
			if !slices.ContainsFunc(candidates, func(w watched) bool { return shapeKey(w.newest) == shape }) {
				delete(turns, shape)
			}
		}
	}

	for id, owed := range r.cadenceAt {
		candidates, ok := repositories[id]
		if !ok {
			delete(r.cadenceAt, id)

			continue
		}

		for shape := range owed {
			if !slices.ContainsFunc(candidates, func(w watched) bool { return shapeKey(w.newest) == shape }) {
				delete(owed, shape)
			}
		}
	}

	for id, tags := range r.tags {
		candidates, ok := repositories[id]
		if !ok {
			delete(r.tags, id)

			continue
		}

		for golden := range tags {
			if !slices.ContainsFunc(candidates, func(w watched) bool { return w.newest.ID == golden }) {
				delete(tags, golden)
			}
		}
	}
}

// staleBy says whether changes make w's newest golden stale, and why: a head that moved past
// a comparison that cannot list every file, or a change to a path it watches.
func staleBy(w watched, changes github.HeadChanges) (workspace.RebuildReason, bool) {
	if !changes.Compared {
		return "", false
	}

	if changes.Truncated {
		return workspace.RebuildTruncated, true
	}

	if slices.ContainsFunc(changes.Files, w.rebuild.Watches) {
		return workspace.RebuildChanged, true
	}

	return "", false
}

// cadence owes a rebuild at the head last read once the newest golden, the last rebuild's start
// and its outcome are each older than its declaration's cadence; never while one is owed or
// builds, so a refused or failed one waits a whole cadence too.
func (r *Rebuilds) cadence(ctx context.Context, w watched, row workspace.GoldenRebuild, now time.Time) error {
	if !w.optedIn || w.rebuild.Every == 0 || row.Head == "" || row.QueuedCommit != "" || row.BuildingGolden != "" {
		return nil
	}

	// FROM THIS SIZE'S OWN LAST REBUILD (#519): the row is the repository's, so its start and outcome
	// count only where its last rebuild was of this size, or of a size it cannot tell; another size's
	// rebuild never puts this one's cadence off.
	since := w.newest.PublishedAt

	ofThis, err := r.lastRebuildOf(ctx, row, w.newest)
	if err != nil {
		return err
	}

	if ofThis {
		since = max(since, row.StartedAt, row.LastAt)
	}

	at, err := time.Parse(time.RFC3339Nano, since)
	if err != nil {
		return fmt.Errorf("workspacectl: repository %s's cadence is counted from %q: %w", w.newest.Scope, since, err)
	}

	if owed, ok := r.cadenceAt[w.newest.RepositoryID][shapeKey(w.newest)]; ok && owed.After(at) {
		at = owed
	}

	if now.Before(at.Add(w.rebuild.Every)) {
		return nil
	}

	queued, err := r.alloc.QueueGoldenRebuild(ctx, w.newest.RepositoryID, w.newest.Scope, row.Head,
		workspace.RebuildCadence, w.newest.ID)
	if err == nil && queued {
		if r.cadenceAt[w.newest.RepositoryID] == nil {
			r.cadenceAt[w.newest.RepositoryID] = map[string]time.Time{}
		}

		r.cadenceAt[w.newest.RepositoryID][shapeKey(w.newest)] = now
		r.log.Info("a golden is owed its cadence's rebuild", "repository", w.newest.Scope, "head", row.Head,
			"every", w.rebuild.Every, "golden", w.newest.ID)
	}

	return err
}

// lastRebuildOf says whether row's last rebuild was of g's size, true where it cannot tell (no golden
// recorded, or one whose record is gone), so the repository's start and outcome then count.
func (r *Rebuilds) lastRebuildOf(ctx context.Context, row workspace.GoldenRebuild, g workspace.Golden) (bool, error) {
	if row.LastGolden == "" {
		return true, nil
	}

	last, err := r.alloc.Golden(ctx, row.LastGolden)

	switch {
	case errors.Is(err, alloc.ErrGoldenNotFound):
		return true, nil
	case err != nil:
		return false, err
	}

	return last.VCPU == g.VCPU && last.Memory == g.Memory, nil
}

// ask asks the rebuild a repository is owed, once min_interval has passed since its last:
// admitted as an operator's build is, at its default branch, with what its newest golden was
// built with; refused, and recorded so, when that is not admitted or its declaration there no
// longer opts in; left owed when GitHub could not tell, no host has room, or the cap is spent.
func (r *Rebuilds) ask(ctx context.Context, settings config.GoldenSettings, w watched, row workspace.GoldenRebuild,
	now time.Time,
) error {
	if row.QueuedCommit == "" || row.BuildingGolden != "" {
		return nil
	}

	g := w.newest

	// OWED AGAINST A GOLDEN NO LONGER THE NEWEST, another published since: what it was owed for
	// may be held by the newest already, so it is forgotten, and the next poll, comparing the
	// newest, decides again.
	if row.QueuedAgainst != g.ID {
		if _, err := r.alloc.DropGoldenRebuild(ctx, row.RepositoryID, row.QueuedCommit); err != nil {
			return err
		}

		delete(r.tags, row.RepositoryID)
		delete(r.polled, row.RepositoryID)
		r.log.Info("an owed rebuild was decided against a golden no longer the newest; it is decided again",
			"repository", row.Scope, "against", row.QueuedAgainst, "newest", g.ID)

		return nil
	}

	if until, ok := r.waitUntil[row.RepositoryID]; ok && now.Before(until) {
		return nil
	}

	// REFUSED FOR STORAGE, ASKED AGAIN ONLY ONCE ROOM IS FREED, OR ONCE IT IS OWED ANEW (#516 stage 4c).
	if held, err := r.storage.holds(ctx, r.alloc, rebuildKey(row.RepositoryID), owedKey(row), now); held ||
		err != nil {
		return err
	}

	// A REBUILD OF ITS GOLDEN NO HOST COULD RESTORE BUILDS (#1928): it is waited for, since two builds
	// of one scope would race to be its newest, and once published it is the newest this compares.
	unsettled, err := r.alloc.UnsettledGoldens(ctx)
	if err != nil {
		return err
	}

	for i := range unsettled {
		u := &unsettled[i]
		if _, ok := workspace.UnrestorableRebuildOf(u.RequestedBy); ok && stillBuilding(u) && sameScope(u, &g) {
			return nil
		}
	}

	// THE CAP READ BEFORE GITHUB IS ASKED, so a rebuild that could not start costs nothing; the
	// transaction that starts one counts it again, its own rows alone. The rebuilds of goldens no host
	// could restore still building are counted here beside them.
	building, err := r.alloc.GoldenRebuildsBuilding(ctx)
	if err != nil {
		return err
	}

	building += unrestorableBuilding(unsettled)

	if building >= settings.MaxConcurrentBuilds {
		if said, ok := r.capSaid[row.RepositoryID]; !ok || !now.Before(said.Add(settings.Poll)) {
			r.capSaid[row.RepositoryID] = now
			r.log.Info("a golden's rebuild waits for the deployment's cap", "repository", row.Scope,
				"building", building, "max_concurrent_builds", settings.MaxConcurrentBuilds)
		}

		return nil
	}

	if row.StartedAt != "" {
		started, err := time.Parse(time.RFC3339Nano, row.StartedAt)
		if err != nil {
			return fmt.Errorf("workspacectl: repository %s's last rebuild started at %q: %w", row.Scope,
				row.StartedAt, err)
		}

		if now.Before(started.Add(settings.MinInterval)) {
			return nil
		}
	}

	req := alloc.GoldenBuildRequest{Kind: workspace.GoldenRepository, Scope: g.Scope, Image: g.Image, VCPU: g.VCPU,
		Memory: g.Memory, RequestedBy: "billet: rebuild of " + g.ID + " for its default branch at " +
			row.QueuedCommit + " (" + string(row.QueuedReason) + ")"}

	// THE SIZES THE DECLARATION AT THE HEAD DECLARES, read with no operator's network, so no size's
	// override decides whether any size is admitted (#519); its own size while the head still declares
	// it, else the first it declares: a size dropped is never asked again, which would refuse it at
	// every head and hold every other size's rebuild behind it, and its golden is left as it is.
	//
	// READ WITH AN IMAGE THE DEPLOYMENT STILL ALLOWS: g's, or, where it is no longer, another size's, so
	// a dropped size's image never vetoes the size built, whose own image is admitted below.
	if !r.cfg.AllowsGoldenImage(req.Image) {
		for i := range w.starting {
			if r.cfg.AllowsGoldenImage(w.starting[i].Image) {
				req.Image = w.starting[i].Image

				break
			}
		}
	}

	builds, err := AdmitGoldenBuilds(ctx, r.cfg, r.access, req, DeclarationRead{EverySize: true})

	var admitted alloc.GoldenBuildRequest
	if err == nil {
		admitted = rebuildOfShape(builds, g.VCPU, g.Memory)
	}

	// THE SETTINGS OF THE SIZE IT IS BUILT IN: an operator's image and network for its golden while
	// its size is declared; else the newest golden of the size it becomes, where the repository has
	// one, a size declared again among them; else the image the declaration was read with and the new
	// declaration's network, never the dropped size's override. Admitted again with them wherever they
	// differ from the first read's.
	if err == nil {
		from := &g
		if admitted.VCPU != g.VCPU || admitted.Memory != g.Memory {
			if from, err = w.own.NewestOfShape(admitted.VCPU, admitted.Memory); err != nil {
				return err
			}
		}

		var network *workspace.Network

		image := req.Image
		if from != nil {
			image = from.Image

			if network, err = namedNetwork(from); err != nil {
				return r.refuse(ctx, w, row, fmt.Sprintf("golden %s's recorded network does not read: %v",
					from.ID, err))
			}
		}

		if image != req.Image || network != nil {
			again := req
			again.Image, again.VCPU, again.Memory, again.Network = image, admitted.VCPU, admitted.Memory, network
			admitted, err = AdmitGoldenBuild(ctx, r.cfg, r.access, again, DeclarationRead{})
		}
	}

	switch {
	case err != nil && ctx.Err() != nil:
		return ctx.Err()
	case err != nil && AdmissionWaits(err):
		r.waitUntil[row.RepositoryID] = now.Add(settings.Poll)
		r.log.Info("a golden's rebuild waits: GitHub could not tell", "repository", g.Scope, "error", err)

		return nil
	case err != nil && errors.Is(err, alloc.ErrWorkspaceRefused):
		return r.refuse(ctx, w, row, err.Error())
	case err != nil:
		// NEITHER A REFUSAL NOR GITHUB'S COULD-NOT-TELL, a configuration that cannot admit any
		// build say: it waits a poll too, never asked of GitHub every pass.
		r.waitUntil[row.RepositoryID] = now.Add(settings.Poll)

		return err
	case admitted.RepositoryID != g.RepositoryID:
		return r.refuse(ctx, w, row, fmt.Sprintf("%s is repository %d now, and its golden is %d's", g.Scope,
			admitted.RepositoryID, g.RepositoryID))
	case admitted.Rebuild == "":
		return r.refuse(ctx, w, row, fmt.Sprintf("its %s at %s does not say rebuild", goldenspec.Path,
			admitted.ApplicationCommit))
	}

	golden, err := r.alloc.RequestGoldenRebuild(ctx, admitted, row.QueuedCommit, g.ID, settings.MaxConcurrentBuilds)

	switch {
	case refusedForStorage(err):
		// HELD, NOT ASKED AGAIN EVERY POLL: a deployment at its limit has no room for a rebuild's second disk
		// until something's removal is proved, and its cadence, once due, owes it anew.
		r.log.Warn("a golden's rebuild is refused for storage; it is asked again once room is freed, or once "+
			"it is owed anew", "repository", g.Scope, "reason", err)

		return r.storage.hold(ctx, r.alloc, rebuildKey(row.RepositoryID), owedKey(row), now.Add(holdBound(w)))
	case errors.Is(err, alloc.ErrRebuildsAtCap), errors.Is(err, alloc.ErrNoCapacity):
		r.waitUntil[row.RepositoryID] = now.Add(settings.Poll)
		r.log.Info("a golden's rebuild waits for room", "repository", g.Scope, "reason", err)

		return nil
	case err != nil:
		// THE LEDGER'S OWN NO, a seal or a write that failed: it waits a poll, since the
		// admission before it asked GitHub.
		r.waitUntil[row.RepositoryID] = now.Add(settings.Poll)

		return err
	}

	delete(r.waitUntil, row.RepositoryID)
	r.log.Info("a golden's rebuild was asked", "repository", g.Scope, "golden", golden.ID, "replaces", g.ID,
		"commit", admitted.ApplicationCommit, "reason", row.QueuedReason)

	return nil
}

// refuse records an owed rebuild that will not be asked, for detail: a warning where the
// repository opted in, and only a note where it did not, whose declaration was watched for
// an opt-in it does not make.
func (r *Rebuilds) refuse(ctx context.Context, w watched, row workspace.GoldenRebuild, detail string) error {
	refused, err := r.alloc.RefuseGoldenRebuild(ctx, row.RepositoryID, row.QueuedCommit, detail)
	if err != nil || !refused {
		return err
	}

	level := slog.LevelWarn
	if !w.optedIn {
		level = slog.LevelInfo
	}

	r.log.Log(ctx, level, "a golden's rebuild was refused; its newest golden stays its newest",
		"repository", row.Scope, "head", row.QueuedCommit, "detail", detail)

	return nil
}

// settle records what became of a repository's rebuild once its golden says.
func (r *Rebuilds) settle(ctx context.Context, repositoryID int64) error {
	got, err := r.alloc.SettleGoldenRebuild(ctx, repositoryID)
	if err != nil {
		return err
	}

	switch got.Outcome {
	case workspace.RebuildPublished:
		r.log.Info("a golden's rebuild was published", "repository_id", repositoryID, "golden", got.Golden,
			"retired", got.Retired)
	case workspace.RebuildSuperseded:
		r.log.Info("a golden's rebuild was retired: another golden was published since it was asked",
			"repository_id", repositoryID, "golden", got.Golden)
	case workspace.RebuildFailed:
		r.log.Warn("a golden's rebuild failed; its newest golden stays its newest", "repository_id", repositoryID,
			"golden", got.Golden)
	}

	return nil
}

// operatorsNetwork is the network an operator named for g's build, which a rebuild keeps: one
// recorded that is not the one its declaration declares. A golden whose network is its
// declaration's, or that records none, gives none, and its rebuild takes its new
// declaration's.
func operatorsNetwork(g workspace.Golden) (*workspace.Network, error) {
	if g.Network == "" {
		return nil, nil //nolint:nilnil // none recorded is a state, not an error
	}

	spec, err := goldenspec.Decode([]byte(g.Application))
	if err != nil {
		return nil, err
	}

	if spec.Network != nil {
		declared, err := workspace.Network{Allow: slices.Clone(spec.Network.Egress),
			PreviewPorts: slices.Clone(spec.Network.PreviewPorts), Level: spec.Network.Level,
			PackageManagers: spec.Network.PackageManagers}.Encode()
		if err != nil {
			return nil, err
		}

		if declared == g.Network {
			return nil, nil //nolint:nilnil // the declaration's own is no override
		}
	}

	n, err := workspace.ParseNetwork(g.Network)
	if err != nil {
		return nil, err
	}

	return &n, nil
}

// commitOf says s is a whole commit.
func commitOf(s string) bool {
	return len(s) == 40 && strings.Trim(s, "0123456789abcdef") == ""
}

// maxOpenGoldenRequests bounds the open requests one pass reads.
const maxOpenGoldenRequests = 500

// requests settles every open request for a first golden from the ledger, then approves each one
// still requested that server.workspaces.goldens.pre_approved names, through the operator's own
// path (ApproveGoldenRequest): refused, and recorded so, when admission refuses it; left to wait
// a poll when GitHub could not tell or no host has room.
func (r *Rebuilds) requests(ctx context.Context, settings config.GoldenSettings) error {
	open, err := r.alloc.GoldenRequests(ctx, false, maxOpenGoldenRequests)
	if err != nil {
		return err
	}

	var errs []error

	now := r.now()

	for i := range open {
		req := &open[i]

		settled, err := r.alloc.SettleGoldenRequest(ctx, req.ID)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		if settled != "" {
			delete(r.requestWaits, req.ID)
			r.log.Info("a request for a first golden was settled", "request", req.ID, "repository", req.Scope,
				"state", settled)

			continue
		}

		if req.State != workspace.GoldenRequestRequested {
			continue
		}

		entry, ok := r.cfg.PreApprovalFor(req.Scope)
		if !ok {
			continue
		}

		if until, ok := r.requestWaits[req.ID]; ok && now.Before(until) {
			continue
		}

		// REFUSED FOR STORAGE, APPROVED AGAIN ONLY ONCE ROOM IS FREED (#516 stage 4c).
		if held, err := r.storage.holds(ctx, r.alloc, requestKey(req.ID), "", now); held || err != nil {
			if err != nil {
				errs = append(errs, err)
			}

			continue
		}

		built, err := ApproveGoldenRequest(ctx, r.cfg, r.access, r.alloc, req.ID, alloc.GoldenBuildRequest{
			Image: entry.Image, VCPU: entry.VCPU, Memory: entry.Memory}, "pre-approved")

		switch {
		case err != nil && ctx.Err() != nil:
			return ctx.Err()
		case err != nil && (AdmissionWaits(err) || errors.Is(err, alloc.ErrNoCapacity)):
			r.requestWaits[req.ID] = now.Add(settings.Poll)
			r.log.Info("a pre-approved request for a first golden waits", "request", req.ID, "repository",
				req.Scope, "reason", err)
		case errors.Is(err, alloc.ErrHasGolden):
			// SETTLED NEXT PASS, as answered by the golden published since it was asked.
		case refusedForStorage(err):
			// REFUSED FOR STORAGE IS NO REFUSAL OF THE REQUEST (#516 stage 4c): the deployment has no room
			// now, which a removal frees. What the limit summed, other owners' workspaces among it, stays in
			// the operator's log, never the request's detail, which its requester reads.
			r.log.Warn("a pre-approved request for a first golden waits for storage", "request", req.ID,
				"repository", req.Scope, "reason", err)

			if herr := r.storage.hold(ctx, r.alloc, requestKey(req.ID), "", now.Add(storageHoldMost)); herr != nil {
				errs = append(errs, herr)
			}
		case err != nil && errors.Is(err, alloc.ErrWorkspaceRefused):
			refused, rerr := r.alloc.RefuseGoldenRequest(ctx, req.ID, "pre-approval", err.Error())
			if rerr != nil {
				errs = append(errs, rerr)
			}

			// ONLY A REFUSAL RECORDED IS SAID: one cancelled or approved meanwhile was refused by
			// nobody.
			if refused {
				r.log.Warn("a pre-approved request for a first golden was refused", "request", req.ID,
					"repository", req.Scope, "detail", err)
			}
		case err != nil:
			r.requestWaits[req.ID] = now.Add(settings.Poll)
			errs = append(errs, err)
		default:
			delete(r.requestWaits, req.ID)
			for i := range built {
				g := &built[i]
				r.log.Info("a pre-approved request for a first golden is building", "request", req.ID,
					"repository", req.Scope, "golden", g.ID, "vcpu", g.VCPU, "memory", g.Memory,
					"pre_approved", entry.Repository)
			}
		}
	}

	return errors.Join(errs...)
}

// storageHoldMost is the longest a build refused for storage is held with no room freed before it is asked
// again (#516 stage 4c), where nothing else would owe it anew.
const storageHoldMost = 24 * time.Hour

// rebuildKey, requestKey and unrestorableKey name what a storage hold holds.
func rebuildKey(repository int64) string { return "rebuild:" + strconv.FormatInt(repository, 10) }

func requestKey(id string) string { return "request:" + id }

func unrestorableKey(id string) string { return "unrestorable:" + id }

// owedKey is what a rebuild is owed for, its head, its reason and the golden it replaces: a comparison that
// owes the same again is the same obligation, whenever it was written.
func owedKey(row workspace.GoldenRebuild) string {
	return row.QueuedCommit + " " + string(row.QueuedReason) + " " + row.QueuedAgainst
}

// holdBound is how long a rebuild refused for storage is held with no room freed: its declaration's cadence,
// or storageHoldMost where it declares none.
func holdBound(w watched) time.Duration {
	if w.rebuild.Every > 0 {
		return w.rebuild.Every
	}

	return storageHoldMost
}
