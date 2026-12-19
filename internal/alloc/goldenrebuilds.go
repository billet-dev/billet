package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
	"github.com/billet-dev/billet/internal/workspace"
)

// ErrRebuildsAtCap is a rebuild not asked because server.workspaces.goldens'
// max_concurrent_builds rebuilds are building already: it stays owed, and is asked once one
// ends.
var ErrRebuildsAtCap = errors.New("alloc: as many golden rebuilds as the deployment allows are building")

// GoldenRebuilds lists every repository's rebuilds, by name.
func (a *Allocator) GoldenRebuilds(ctx context.Context) ([]workspace.GoldenRebuild, error) {
	var out []workspace.GoldenRebuild

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListGoldenRebuilds(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list golden rebuilds: %w", err)
		}

		out = make([]workspace.GoldenRebuild, 0, len(rows))
		for i := range rows {
			out = append(out, rebuildFrom(&rows[i]))
		}

		return nil
	})

	return out, err
}

// GoldenRebuildOf is one repository's rebuilds, false when none was ever recorded.
func (a *Allocator) GoldenRebuildOf(ctx context.Context, repositoryID int64) (workspace.GoldenRebuild, bool, error) {
	var (
		out   workspace.GoldenRebuild
		found bool
	)

	err := a.db.View(ctx, func(tx querier) error {
		r, err := state.ReadQueries(tx).ReadGoldenRebuild(ctx, repositoryID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("alloc: read repository %d's golden rebuilds: %w", repositoryID, err)
		}

		out, found = rebuildFrom(&r), true

		return nil
	})

	return out, found, err
}

// RecordGoldenPoll records what a poll read of a repository's default branch: its head and
// GitHub's tag for that answer, or, with detail, why it could not tell, the head kept.
func (a *Allocator) RecordGoldenPoll(ctx context.Context, repositoryID int64, scope, head, etag, detail string) error {
	if repositoryID <= 0 || scope == "" {
		return fmt.Errorf("%w: a rebuild's repository is named by GitHub's id and its name", ErrWorkspaceRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		if err := q.EnsureGoldenRebuild(ctx, ledgerdb.EnsureGoldenRebuildParams{RepositoryID: repositoryID,
			Scope: scope}); err != nil {
			return fmt.Errorf("alloc: record repository %d's rebuilds: %w", repositoryID, err)
		}

		_, err := q.RecordGoldenRebuildPoll(ctx, ledgerdb.RecordGoldenRebuildPollParams{RepositoryID: repositoryID,
			Head: head, HeadEtag: etag, HeadSeenAt: ts(a.now()), PollDetail: boundDetail(detail)})
		if err != nil {
			return fmt.Errorf("alloc: record repository %d's poll: %w", repositoryID, err)
		}

		return nil
	})
}

// QueueGoldenRebuild owes a repository a rebuild at commit for reason, decided against
// against, the repository's newest golden; a newer one takes an older's place. It says whether
// it is owed: never while one builds, whose golden decides it once published, and a change
// never again at the head whose last rebuild failed or was refused.
func (a *Allocator) QueueGoldenRebuild(ctx context.Context, repositoryID int64, scope, commit string,
	reason workspace.RebuildReason, against string,
) (bool, error) {
	switch {
	case against == "":
		return false, fmt.Errorf("%w: a rebuild is owed against the golden it would replace", ErrWorkspaceRefused)
	case repositoryID <= 0 || scope == "":
		return false, fmt.Errorf("%w: a rebuild's repository is named by GitHub's id and its name",
			ErrWorkspaceRefused)
	case !commitRule.MatchString(commit):
		return false, fmt.Errorf("%w: a rebuild is owed at a whole commit", ErrWorkspaceRefused)
	case !reason.Valid():
		return false, fmt.Errorf("%w: a rebuild owed for %q, which billet does not write", ErrWorkspaceRefused, reason)
	}

	var queued bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		if err := q.EnsureGoldenRebuild(ctx, ledgerdb.EnsureGoldenRebuildParams{RepositoryID: repositoryID,
			Scope: scope}); err != nil {
			return fmt.Errorf("alloc: record repository %d's rebuilds: %w", repositoryID, err)
		}

		rows, err := q.QueueGoldenRebuild(ctx, ledgerdb.QueueGoldenRebuildParams{RepositoryID: repositoryID,
			QueuedCommit: commit, QueuedReason: string(reason), QueuedAt: ts(a.now()), QueuedAgainst: against})
		if err != nil {
			return fmt.Errorf("alloc: owe repository %d a rebuild: %w", repositoryID, err)
		}

		queued = rows == 1

		return nil
	})

	return queued, err
}

// RequestGoldenRebuild asks the rebuild a repository is owed at queued: the golden req
// describes, its builder placed and charged as RequestGoldenBuild's are, recorded IN THE SAME
// TRANSACTION that moves the repository's row from owed to building, so a rebuild is asked
// once whatever stops between the two. Refused, nothing is written, when the row no longer
// owes that commit or one builds already, and ErrRebuildsAtCap when maxBuilding rebuilds
// are building across the deployment. replaces is the repository's newest golden now, which
// the rebuild retires once it is published.
func (a *Allocator) RequestGoldenRebuild(ctx context.Context, req GoldenBuildRequest, queued, replaces string,
	maxBuilding int,
) (workspace.Golden, error) {
	if req.Kind != workspace.GoldenRepository || req.RepositoryID <= 0 {
		return workspace.Golden{}, fmt.Errorf("%w: a rebuild is a repository's golden, named by GitHub's id",
			ErrWorkspaceRefused)
	}

	if maxBuilding < 1 {
		return workspace.Golden{}, fmt.Errorf("%w: a deployment builds at least one rebuild at once",
			ErrWorkspaceRefused)
	}

	g, _, err := a.requestGoldenBuild(ctx, req, func(tx *sql.Tx, golden workspace.Golden) error {
		q := state.WriteQueries(tx)

		rows, err := q.StartGoldenRebuild(ctx, ledgerdb.StartGoldenRebuildParams{RepositoryID: req.RepositoryID,
			QueuedCommit: queued, BuildingGolden: golden.ID, Replaces: replaces, StartedAt: golden.CreatedAt})
		if err != nil {
			return fmt.Errorf("alloc: start repository %d's rebuild: %w", req.RepositoryID, err)
		}

		if rows != 1 {
			return fmt.Errorf("%w: repository %d owes no rebuild at %s, or one builds already", ErrWorkspaceRefused,
				req.RepositoryID, queued)
		}

		// THE CAP COUNTED WHERE IT IS SPENT, this rebuild among it, in the transaction that
		// moved its row, so two passes never both take the last; past it, the move is taken
		// back with the golden.
		building, err := q.CountBuildingGoldenRebuilds(ctx)
		if err != nil {
			return fmt.Errorf("alloc: count the rebuilds building: %w", err)
		}

		if building > int64(maxBuilding) {
			return fmt.Errorf("%w: %d building, %d allowed", ErrRebuildsAtCap, building-1, maxBuilding)
		}

		return nil
	})

	return g, err
}

// RefuseGoldenRebuild records an owed rebuild that will not be asked, for detail, and owes
// none again at its head: only the one owed at queued, and only while none builds.
func (a *Allocator) RefuseGoldenRebuild(ctx context.Context, repositoryID int64, queued, detail string) (bool,
	error,
) {
	var refused bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		rows, err := state.WriteQueries(tx).RefuseGoldenRebuild(ctx, ledgerdb.RefuseGoldenRebuildParams{
			RepositoryID: repositoryID, QueuedCommit: queued, LastDetail: boundDetail(detail), LastAt: ts(a.now())})
		if err != nil {
			return fmt.Errorf("alloc: refuse repository %d's rebuild: %w", repositoryID, err)
		}

		refused = rows == 1

		return nil
	})

	return refused, err
}

// DropGoldenRebuild forgets an owed rebuild decided against a golden no longer the newest,
// recording no outcome, so the next poll decides again: only the one owed at queued, and only
// while none builds.
func (a *Allocator) DropGoldenRebuild(ctx context.Context, repositoryID int64, queued string) (bool, error) {
	var dropped bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		rows, err := state.WriteQueries(tx).DropGoldenRebuild(ctx, ledgerdb.DropGoldenRebuildParams{
			RepositoryID: repositoryID, QueuedCommit: queued})
		if err != nil {
			return fmt.Errorf("alloc: drop repository %d's owed rebuild: %w", repositoryID, err)
		}

		dropped = rows == 1

		return nil
	})

	return dropped, err
}

// GoldenRebuildsBuilding is how many rebuilds are building across the deployment: a read to
// skip asking GitHub when the cap is spent, never the gate itself, which RequestGoldenRebuild
// counts in its own transaction.
func (a *Allocator) GoldenRebuildsBuilding(ctx context.Context) (int, error) {
	var n int64

	err := a.db.View(ctx, func(tx querier) error {
		var err error
		if n, err = state.ReadQueries(tx).CountBuildingGoldenRebuilds(ctx); err != nil {
			return fmt.Errorf("alloc: count the rebuilds building: %w", err)
		}

		return nil
	})

	return int(n), err
}

// RebuildSettled is what SettleGoldenRebuild found of a repository's rebuild.
type RebuildSettled struct {
	// Outcome is what became of it, empty while it builds or when none was building.
	Outcome workspace.RebuildOutcome
	// Golden is the rebuild's golden, and Retired the golden it replaced once retired with its
	// publish, empty when it retired none.
	Golden, Retired string
}

// SettleGoldenRebuild records what became of the rebuild a repository's row says builds,
// once its golden says: published, the golden it replaced RETIRED IN THE SAME TRANSACTION,
// unless that is the repository's newest published golden still; or failed, ended or gone,
// its repository's newest left as it is and its head owed no rebuild again. A rebuild still
// building or publishing is left.
func (a *Allocator) SettleGoldenRebuild(ctx context.Context, repositoryID int64) (RebuildSettled, error) {
	var out RebuildSettled

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		row, err := q.ReadGoldenRebuild(ctx, repositoryID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("alloc: read repository %d's rebuilds: %w", repositoryID, err)
		case row.BuildingGolden == "":
			return nil
		}

		golden, err := readGoldenTx(ctx, q, row.BuildingGolden)
		if err != nil {
			return err
		}

		settle := ledgerdb.SettleGoldenRebuildParams{RepositoryID: repositoryID, BuildingGolden: golden.ID,
			LastAt: ts(a.now())}

		switch golden.State {
		case workspace.GoldenBuilding, workspace.GoldenPublishing:
			return nil
		case workspace.GoldenPublished:
			newer, err := publishedSinceAskedTx(ctx, q, golden, row.Replaces)
			if err != nil {
				return err
			}

			// ANOTHER GOLDEN PUBLISHED SINCE IT WAS ASKED, an operator's say, is what its
			// repository chose since: the rebuild, built against what that one replaced, is
			// retired itself rather than displace it.
			if newer != "" {
				if err := setGoldenTx(ctx, q, a, golden.ID, workspace.GoldenPublished, workspace.GoldenRetired,
					"superseded by golden "+newer+", published since this rebuild was asked"); err != nil {
					return err
				}

				// WHAT IT REPLACED IS OLDER STILL, retired as it would have been, unless it is
				// the newest.
				replaced, err := retireReplacedTx(ctx, q, a, golden, row.Replaces)
				if err != nil {
					return err
				}

				settle.LastOutcome = string(workspace.RebuildSuperseded)
				settle.LastDetail = "published, then retired: golden " + newer + " was asked and published since it " +
					"was asked"
				if replaced != "" {
					settle.LastDetail += "; retired golden " + replaced + ", which it replaced"
				}

				out.Retired = golden.ID

				break
			}

			// UNDER A STORAGE LIMIT, A REBUILD WHOSE DISK NO CAPTURE OR FIND READ DISPLACES NOTHING (#516):
			// every create from it would be refused, and its builder, gone, can no longer be read; the
			// golden it would have replaced, read and published, stays, and the rebuild is retired
			// itself, failed at its head.
			if kept, err := keptForUnreadTx(ctx, q, a, golden, row.Replaces); err != nil {
				return err
			} else if kept != "" {
				detail := "its disk was not read, and under a storage limit no create could start from it; " +
					"golden " + kept + ", which it would have replaced, stays"

				if err := setGoldenTx(ctx, q, a, golden.ID, workspace.GoldenPublished, workspace.GoldenRetired,
					detail); err != nil {
					return err
				}

				settle.LastOutcome = string(workspace.RebuildFailed)
				settle.LastDetail = boundDetail("published, then retired: " + detail)
				settle.FailedHead = golden.ApplicationCommit
				out.Retired = golden.ID

				break
			}

			settle.LastOutcome = string(workspace.RebuildPublished)

			retired, err := retireReplacedTx(ctx, q, a, golden, row.Replaces)
			if err != nil {
				return err
			}

			out.Retired = retired
			if retired != "" {
				settle.LastDetail = "published; retired golden " + retired + ", which it replaced"
			} else {
				settle.LastDetail = "published"
			}
		case workspace.GoldenRetired, workspace.GoldenRemoving, workspace.GoldenRemoved:
			// PUBLISHED AND MOVED ON BEFORE THIS SETTLE, an operator's retirement say: it was
			// built, and nothing of its repository's is retired for it.
			if golden.PublishedAt != "" {
				settle.LastOutcome = string(workspace.RebuildPublished)
				settle.LastDetail = boundDetail(fmt.Sprintf("published, and %s before it was settled", golden.State))

				break
			}

			fallthrough
		default:
			settle.LastOutcome = string(workspace.RebuildFailed)
			settle.LastDetail = boundDetail(fmt.Sprintf("golden %s is %s: %s", golden.ID, golden.State, golden.Detail))
			settle.FailedHead = golden.ApplicationCommit
		}

		rows, err := q.SettleGoldenRebuild(ctx, settle)
		if err != nil {
			return fmt.Errorf("alloc: settle repository %d's rebuild: %w", repositoryID, err)
		}

		if rows != 1 {
			return fmt.Errorf("%w: repository %d's rebuild %s was settled meanwhile", ErrWorkspaceRefused, repositoryID,
				golden.ID)
		}

		out.Outcome, out.Golden = workspace.RebuildOutcome(settle.LastOutcome), golden.ID

		return nil
	})

	return out, err
}

// keptForUnreadTx is replaces, when a storage limit is set, rebuilt's disk is unread and replaces is a
// published golden whose disk is read: the golden a rebuild no create could start from leaves in place
// (#516). Empty otherwise.
func keptForUnreadTx(ctx context.Context, q state.WriteOps, a *Allocator, rebuilt workspace.Golden,
	replaces string,
) (string, error) {
	if !a.storage.Bounds() || rebuilt.DiskBytes > 0 || replaces == "" {
		return "", nil
	}

	replaced, err := readGoldenTx(ctx, q, replaces)
	if err != nil {
		return "", err
	}

	if replaced.State != workspace.GoldenPublished || replaced.DiskBytes <= 0 {
		return "", nil
	}

	return replaced.ID, nil
}

// publishedSinceAskedTx is a published golden of rebuilt's repository, other than rebuilt and
// replaces, asked since rebuilt was asked (and so published since), or empty for none: one asked
// before it holds older content, which the rebuild replaces as it would the golden it was asked
// against.
func publishedSinceAskedTx(ctx context.Context, q state.WriteOps, rebuilt workspace.Golden, replaces string,
) (string, error) {
	published, err := q.ListPublishedGoldens(ctx)
	if err != nil {
		return "", fmt.Errorf("alloc: list the published goldens: %w", err)
	}

	for i := range published {
		g := &published[i]
		// OF THE SAME SIZE (#519): another size's golden holds none of this one's content.
		if g.Kind == string(workspace.GoldenRepository) && g.RepositoryID == rebuilt.RepositoryID &&
			g.Vcpu == int64(rebuilt.VCPU) && g.Memory == int64(rebuilt.Memory) &&
			g.ID != rebuilt.ID && g.ID != replaces && g.CreatedAt > rebuilt.CreatedAt {
			return g.ID, nil
		}
	}

	return "", nil
}

// retireReplacedTx retires replaces, the golden a published rebuild replaced, when it is
// still published and is not its repository's newest published golden; it says which it
// retired, empty for none.
func retireReplacedTx(ctx context.Context, q state.WriteOps, a *Allocator, rebuilt workspace.Golden,
	replaces string,
) (string, error) {
	if replaces == "" || replaces == rebuilt.ID {
		return "", nil
	}

	old, err := readGoldenTx(ctx, q, replaces)

	switch {
	case errors.Is(err, ErrGoldenNotFound):
		return "", nil
	case err != nil:
		return "", err
	case old.State != workspace.GoldenPublished || old.Kind != workspace.GoldenRepository ||
		old.RepositoryID != rebuilt.RepositoryID || old.VCPU != rebuilt.VCPU || old.Memory != rebuilt.Memory:
		return "", nil
	}

	published, err := q.ListPublishedGoldens(ctx)
	if err != nil {
		return "", fmt.Errorf("alloc: list the published goldens: %w", err)
	}

	// THE NEWEST OF ITS SIZE IS NEVER RETIRED (#519), whoever built it. Newest as a create reads it:
	// the latest publication, and of two published at once the first in the list's order, which is the
	// earlier-made, or the lower id of two made at once too.
	var newest *ledgerdb.Golden

	for i := range published {
		g := &published[i]
		if g.Kind != string(workspace.GoldenRepository) || g.RepositoryID != rebuilt.RepositoryID ||
			g.Vcpu != int64(rebuilt.VCPU) || g.Memory != int64(rebuilt.Memory) {
			continue
		}

		if newest == nil || g.PublishedAt > newest.PublishedAt {
			newest = g
		}
	}

	if newest != nil && newest.ID == old.ID {
		return "", nil
	}

	if err := setGoldenTx(ctx, q, a, old.ID, workspace.GoldenPublished, workspace.GoldenRetired,
		"retired by its rebuild "+rebuilt.ID); err != nil {
		return "", err
	}

	return old.ID, nil
}

func rebuildFrom(r *ledgerdb.GoldenRebuild) workspace.GoldenRebuild {
	return workspace.GoldenRebuild{
		RepositoryID: r.RepositoryID, Scope: r.Scope, Head: r.Head, HeadETag: r.HeadEtag, HeadSeenAt: r.HeadSeenAt,
		PollDetail: r.PollDetail, QueuedCommit: r.QueuedCommit, QueuedReason: workspace.RebuildReason(r.QueuedReason),
		QueuedAt: r.QueuedAt, QueuedAgainst: r.QueuedAgainst, BuildingGolden: r.BuildingGolden, Replaces: r.Replaces, StartedAt: r.StartedAt,
		LastGolden: r.LastGolden, LastOutcome: workspace.RebuildOutcome(r.LastOutcome), LastDetail: r.LastDetail,
		LastAt: r.LastAt, FailedHead: r.FailedHead,
	}
}
