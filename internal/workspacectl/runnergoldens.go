package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// GoldenCopier is how a golden is put on a host ahead of need (Computes.EnsureGolden): published
// where it was captured, fetched elsewhere in the same store.
type GoldenCopier interface {
	EnsureGolden(ctx context.Context, node string, g workspace.Golden) (bool, error)
}

// RunnerGoldens keeps each tier that starts from a snapshot (#939) a published golden of the
// tier's image and shape: built where none is, its builds never asked again while one is building,
// and after one failed only once runnerRetryAfter has passed; the goldens it replaced retired once a
// newer one of the tier is published; and a copy of the newest on every host the tier could be
// placed on, ahead of any launch that would restore it. A loop of its own on the controller alone,
// built only by internal/app.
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

	// waitUntil is when a tier's golden is asked again, in this process, after its build failed or
	// no host had room for it, so a build that cannot succeed never loops against the tier's own
	// capacity; failedSeen is the failed golden each wait began at, so one failure waits once.
	waitUntil  map[string]time.Time
	failedSeen map[string]string
}

// RunnerGoldenOption configures RunnerGoldens.
type RunnerGoldenOption func(*RunnerGoldens)

// WithRunnerGoldenClock sets the clock a wait is read on.
func WithRunnerGoldenClock(now func() time.Time) RunnerGoldenOption {
	return func(r *RunnerGoldens) { r.now = now }
}

// WithRunnerGoldenInterval sets how often the loop passes.
func WithRunnerGoldenInterval(d time.Duration) RunnerGoldenOption {
	return func(r *RunnerGoldens) { r.every = d }
}

// runnerGoldenTick is how often the loop passes, and runnerRetryAfter how long a tier waits after its
// golden's build failed or found no room before it is asked again.
const (
	runnerGoldenTick = time.Minute
	runnerRetryAfter = 30 * time.Minute
)

// runnerGoldensListed bounds the goldens a pass reads, newest first: a tier's newest is all it asks of
// them.
const runnerGoldensListed = 1000

// NewRunnerGoldens is the loop over the ledger a for the tiers of tiers that start from a snapshot,
// putting copies on hosts through copier; nil when none does, since it would have nothing to keep.
func NewRunnerGoldens(a *alloc.Allocator, tiers []config.Tier, copier GoldenCopier, log *slog.Logger,
	opts ...RunnerGoldenOption,
) (*RunnerGoldens, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	var forking []config.Tier

	for _, t := range tiers {
		if t.Forks() {
			forking = append(forking, t)
		}
	}

	if len(forking) == 0 {
		return nil, nil //nolint:nilnil // no tier forks: no loop, which is no error
	}

	r := &RunnerGoldens{alloc: a, tiers: forking, copier: copier, log: log, now: time.Now, every: runnerGoldenTick,
		waitUntil: map[string]time.Time{}, failedSeen: map[string]string{}}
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

// Pass keeps each forking tier's golden: one reading of the ledger's goldens, then each tier in
// turn, a tier's failure said and the next tier kept regardless.
func (r *RunnerGoldens) Pass(ctx context.Context) error {
	goldens, err := r.alloc.Goldens(ctx, true, runnerGoldensListed)
	if err != nil {
		return fmt.Errorf("read the goldens: %w", err)
	}

	var errs []error

	for _, t := range r.tiers {
		if err := r.keep(ctx, t, goldens); err != nil {
			errs = append(errs, fmt.Errorf("tier %s: %w", t.Label, err))
		}
	}

	return errors.Join(errs...)
}

// keep is one tier's pass over goldens, newest first.
func (r *RunnerGoldens) keep(ctx context.Context, t config.Tier, goldens []workspace.Golden) error {
	scope := workspace.RunnerScope(t.Label)
	image := t.ImageFor(config.ProviderFirecracker)

	var (
		current *workspace.Golden
		pending bool
		newest  *workspace.Golden
		older   []workspace.Golden
	)

	for i := range goldens {
		g := &goldens[i]
		if g.Kind != workspace.GoldenRunner || g.Scope != scope {
			continue
		}

		// THE TIER'S OWN: its image and its shape as the configuration says now. A golden of another is
		// never restored for it, and is retired once one of the tier's is published.
		own := g.Image == image && g.VCPU == t.VCPU && g.Memory == t.Memory

		if own && newest == nil {
			newest = g
		}

		switch {
		case own && g.State == workspace.GoldenPublished && current == nil:
			current = g
		case own && (g.State == workspace.GoldenBuilding || g.State == workspace.GoldenPublishing):
			pending = true
		case g.State == workspace.GoldenPublished:
			older = append(older, *g)
		}
	}

	// THE ONES IT REPLACED, once one of the tier's is published: a launch names only the newest.
	if current != nil {
		for _, g := range older {
			if err := r.alloc.RetireGolden(ctx, g.ID); err != nil {
				return fmt.Errorf("retire golden %s: %w", g.ID, err)
			}

			r.log.Info("retired a tier's runner golden a newer one replaced", "tier", t.Label, "golden", g.ID)
		}

		r.copy(ctx, t, *current)
	}

	if current != nil || pending {
		return nil
	}

	// A BUILD THAT FAILED WAITS ITS TIME, once, from when this process first saw it failed.
	now := r.now()

	if newest != nil && newest.State == workspace.GoldenFailed && r.failedSeen[t.Label] != newest.ID {
		r.failedSeen[t.Label] = newest.ID
		r.waitUntil[t.Label] = now.Add(runnerRetryAfter)

		r.log.Warn("a tier's runner golden failed to build, and is asked again later; its runners start cold "+
			"meanwhile", "tier", t.Label, "golden", newest.ID, "detail", newest.Detail, "retry_at",
			r.waitUntil[t.Label])
	}

	if now.Before(r.waitUntil[t.Label]) {
		return nil
	}

	g, _, err := r.alloc.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Kind: workspace.GoldenRunner, Tier: &t, Image: image, VCPU: t.VCPU, Memory: t.Memory,
		RequestedBy: "billet: tier " + t.Label + " starts from a snapshot",
	})

	switch {
	case errors.Is(err, alloc.ErrNoCapacity):
		r.waitUntil[t.Label] = now.Add(runnerRetryAfter)

		r.log.Warn("no host has room for a tier's runner golden's build, which is asked again later; its runners "+
			"start cold meanwhile", "tier", t.Label, "error", err, "retry_at", r.waitUntil[t.Label])

		return nil
	case err != nil:
		return fmt.Errorf("ask its golden's build: %w", err)
	}

	r.log.Info("asked a tier's runner golden's build", "tier", t.Label, "golden", g.ID, "node", g.Node)

	return nil
}

// copy puts the tier's golden on every host the tier could be placed on now. A host it cannot be put
// on is said and asked again next pass; its runners start cold there meanwhile.
func (r *RunnerGoldens) copy(ctx context.Context, t config.Tier, g workspace.Golden) {
	nodes, err := r.alloc.TierNodes(ctx, t)
	if err != nil {
		r.log.Warn("could not read which hosts a tier runs on, so its golden is copied to none this pass",
			"tier", t.Label, "error", err)

		return
	}

	for _, node := range nodes {
		if _, err := r.copier.EnsureGolden(ctx, node, g); err != nil {
			r.log.Warn("a tier's runner golden could not be put on a host it runs on, whose runners start cold "+
				"there meanwhile", "tier", t.Label, "golden", g.ID, "node", node, "error", err)
		}
	}
}
