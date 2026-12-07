package workspacectl

import (
	"context"
	"errors"
	"fmt"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// RunProof is a scheduled run's owner and repository as its schedule recorded them, by name
// and by GitHub's ids (#1321), and the golden it names, empty for the newest.
type RunProof struct {
	Owner, Organisation, Repository       string
	OwnerID, OrganisationID, RepositoryID int64
	GoldenID                              string
}

// ErrRefusedByGitHub is a scheduled run's owner GitHub said may not write to its repository
// now: a definite refusal, never could-not-tell.
var ErrRefusedByGitHub = errors.New("workspacectl: GitHub refused the owner's write access to the repository")

// ErrOwnerChanged is a scheduled run whose owner or repository, named as its schedule named
// them, is no longer the one its ids record: a login or a repository renamed and its name
// given to another is not the schedule's.
var ErrOwnerChanged = errors.New("workspacectl: the schedule's owner or repository is not the one its ids record")

// ErrGoldenTooOld is a scheduled run whose golden's forks are recorded proving a barrier revision
// below the one a scheduled run needs (guesthold.RunsScheduled, #1321): every fork of it would
// be refused while held, so nothing is started, and the golden must be built again. A golden
// whose revision is not recorded is never this: its fork is judged at its restore.
var ErrGoldenTooOld = errors.New("workspacectl: the run's golden is too old for a scheduled run")

// ProveRun proves a scheduled run's owner may still write to its repository, by GitHub's ids,
// as a create does, before anything is recorded, and chooses its golden and network among the
// proved repository's alone: what alloc.StartRun creates its workspace from. A refusal is
// ErrRefusedByGitHub, ErrOwnerChanged, ErrNoGolden, ErrGoldenNetworkWider or ErrGoldenTooOld;
// anything else is could-not-tell, ErrNotProved wrapping what GitHub or the ledger said.
func (c *Requests) ProveRun(ctx context.Context, p RunProof) (alloc.ScheduledStart, error) {
	proved, err := c.ProveNewOwner(ctx, p.Owner, p.Organisation, p.Repository)

	switch {
	case err != nil:
		return alloc.ScheduledStart{}, err
	case proved.User != p.OwnerID || proved.Organisation != p.OrganisationID || proved.Repository != p.RepositoryID:
		return alloc.ScheduledStart{}, ErrOwnerChanged
	}

	g, err := c.RunGolden(ctx, p.GoldenID, p.Repository, proved.Repository)
	if err != nil {
		return alloc.ScheduledStart{}, err
	}

	if TooOldForRuns(g) {
		return alloc.ScheduledStart{}, ErrGoldenTooOld
	}

	network, err := c.resolveNetwork(nil, g)
	if err != nil {
		return alloc.ScheduledStart{}, err
	}

	return alloc.ScheduledStart{Owner: proved, GoldenID: g.ID, Network: network, MaxPerOwner: c.cfg.MaxPerOwner,
		MinWire: nodeapi.VersionScheduledRuns, BaseImage: c.cfg.BaseImage}, nil
}

// RunGolden is the golden a scheduled run of repository, by GitHub's id, starts from: goldenID,
// its schedule's own, or the repository's newest where it names none. ProveRun chooses by it, and
// a schedule's view says by it which golden its next run would start from (#1321).
func (c *Requests) RunGolden(ctx context.Context, goldenID, repository string, repositoryID int64) (
	workspace.Golden, error,
) {
	if goldenID == "" {
		return c.newestGolden(ctx, repository, repositoryID)
	}

	return c.ownGolden(ctx, goldenID, repository, repositoryID)
}

// TooOldForRuns reports whether g's forks are recorded proving a barrier revision below the one a
// scheduled run needs (#1321). A revision not recorded is never too old: could-not-tell decides
// nothing, and the fork is judged by its own proof at its restore.
func TooOldForRuns(g workspace.Golden) bool {
	return g.BarrierRevision > 0 && !guesthold.RunsScheduled(g.BarrierRevision)
}

// ProveNewOwner proves, as a create does, that owner may write to repository, by GitHub's
// ids, which it answers: what a schedule is recorded with (#1321). GitHub's refusal is
// ErrRefusedByGitHub; a controller that can prove nothing is ErrNotConfigured or
// ErrNoWriteProof; anything else is could-not-tell, ErrNotProved wrapping what GitHub said.
func (c *Requests) ProveNewOwner(ctx context.Context, owner, organisation, repository string) (alloc.ProvedOwner,
	error,
) {
	if c.cfg == nil {
		return alloc.ProvedOwner{}, ErrNotConfigured
	}

	if c.access == nil {
		return alloc.ProvedOwner{}, ErrNoWriteProof
	}

	proved, err := c.access.ProveNewOwner(ctx, owner, organisation, repository)

	switch {
	case errors.Is(err, github.ErrNoWriteAccess), errors.Is(err, github.ErrNotCovered),
		errors.Is(err, github.ErrOutsideTarget):
		return alloc.ProvedOwner{}, fmt.Errorf("%w: %w", ErrRefusedByGitHub, err)
	case err != nil:
		return alloc.ProvedOwner{}, fmt.Errorf("%w: %w", ErrNotProved, err)
	}

	return proved, nil
}
