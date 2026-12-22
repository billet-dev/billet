package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
	"github.com/billet-dev/billet/internal/workspace"
)

var (
	// ErrGoldenRequestNotFound means no request has that id, or, to its requester's own
	// reads, none of theirs does.
	ErrGoldenRequestNotFound = errors.New("alloc: golden request not found")
	// ErrHasGolden is a request for the first golden of a repository that has one published.
	ErrHasGolden = errors.New("alloc: the repository has a golden of its own")
	// ErrGoldenRequestsBounded is a request past what one person, or one repository, may ask in
	// a day: a client that loops asks nothing more.
	ErrGoldenRequestsBounded = errors.New("alloc: too many golden requests in a day")
)

// The bounds on golden requests in any 24 hours, counted in the transaction that records one.
const (
	GoldenRequestsPerPerson     = 10
	GoldenRequestsPerRepository = 5
	goldenRequestWindow         = 24 * time.Hour
)

// RecordGoldenRequest records a person's request for a repository's first golden, the person and
// the repository by GitHub's ids, which the caller proved. It answers the request recorded, or,
// with pending true, the one already open for the repository, which is answered as it is and
// counts nothing. Refused, nothing written, for a repository with a published golden of its own
// (ErrHasGolden), and past GoldenRequestsPerPerson or GoldenRequestsPerRepository in a day
// (ErrGoldenRequestsBounded), each decided in the transaction that records it.
func (a *Allocator) RecordGoldenRequest(ctx context.Context, req workspace.GoldenRequest) (workspace.GoldenRequest,
	bool, error,
) {
	switch {
	case req.RepositoryID <= 0 || req.RequestedByID <= 0:
		return workspace.GoldenRequest{}, false, fmt.Errorf("%w: a golden request names its repository and its "+
			"requester by GitHub's ids", ErrWorkspaceRefused)
	case config.CheckRepository(req.Scope) != nil:
		return workspace.GoldenRequest{}, false, fmt.Errorf("%w: a golden request's repository is owner/name",
			ErrWorkspaceRefused)
	case req.RequestedBy == "":
		return workspace.GoldenRequest{}, false, fmt.Errorf("%w: a golden request names its requester's login",
			ErrWorkspaceRefused)
	case len(req.Note) > workspace.MaxGoldenRequestNote || !utf8.ValidString(req.Note):
		return workspace.GoldenRequest{}, false, fmt.Errorf("%w: a golden request's note is at most %d bytes of "+
			"UTF-8", ErrWorkspaceRefused, workspace.MaxGoldenRequestNote)
	}

	var (
		out     workspace.GoldenRequest
		pending bool
	)

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := refuseIfSealed(ctx, tx); err != nil {
			return err
		}

		q := state.WriteQueries(tx)

		open, err := q.ReadOpenGoldenRequest(ctx, req.RepositoryID)
		if err != nil {
			return fmt.Errorf("alloc: read repository %d's open golden request: %w", req.RepositoryID, err)
		}

		// AN OPEN REQUEST ASKED UNDER THE REPOSITORY'S OLD NAME, never approved, answers no ask of
		// its new one: nothing under that name can build it, so it is withdrawn, saying why, and the
		// ask is recorded afresh. One building, or asked under this name, is the one pending.
		if len(open) > 0 && open[0].State == string(workspace.GoldenRequestRequested) &&
			!strings.EqualFold(open[0].Scope, req.Scope) {
			if _, err := q.CloseGoldenRequest(ctx, ledgerdb.CloseGoldenRequestParams{ID: open[0].ID,
				FromState: open[0].State, ToState: string(workspace.GoldenRequestCancelled), DecidedBy: "billet",
				DecidedAt: ts(a.now()), Detail: boundDetail(fmt.Sprintf("its repository is %s now, and was asked "+
					"for again under that name", req.Scope))}); err != nil {
				return fmt.Errorf("alloc: withdraw request %s of %s's old name: %w", open[0].ID, req.Scope, err)
			}

			open = nil
		}

		if len(open) > 0 {
			out, pending = goldenRequestFrom(&open[0]), true

			return nil
		}

		if golden, err := publishedOwnGoldenTx(ctx, q, req.RepositoryID, req.Scope); err != nil {
			return err
		} else if golden != "" {
			return fmt.Errorf("%w: %s has golden %s published; a workspace of it starts from that", ErrHasGolden,
				req.Scope, golden)
		}

		now := a.now()
		since := ts(now.Add(-goldenRequestWindow))

		mine, err := q.CountGoldenRequestsOfRequesterSince(ctx, ledgerdb.CountGoldenRequestsOfRequesterSinceParams{
			RequestedByID: req.RequestedByID, Since: since})
		if err != nil {
			return fmt.Errorf("alloc: count GitHub user %d's golden requests: %w", req.RequestedByID, err)
		}

		if mine >= GoldenRequestsPerPerson {
			return fmt.Errorf("%w: GitHub user %d asked %d in the last day, and a person asks at most %d",
				ErrGoldenRequestsBounded, req.RequestedByID, mine, GoldenRequestsPerPerson)
		}

		its, err := q.CountGoldenRequestsOfRepositorySince(ctx, ledgerdb.CountGoldenRequestsOfRepositorySinceParams{
			RepositoryID: req.RepositoryID, Since: since})
		if err != nil {
			return fmt.Errorf("alloc: count %s's golden requests: %w", req.Scope, err)
		}

		if its >= GoldenRequestsPerRepository {
			return fmt.Errorf("%w: %s was asked for %d in the last day, and a repository is asked for at most %d",
				ErrGoldenRequestsBounded, req.Scope, its, GoldenRequestsPerRepository)
		}

		id, err := newLeaseID()
		if err != nil {
			return err
		}

		out = workspace.GoldenRequest{ID: id, RepositoryID: req.RepositoryID, Scope: req.Scope,
			OrganisationID: req.OrganisationID, RequestedByID: req.RequestedByID, RequestedBy: req.RequestedBy,
			Note: req.Note, State: workspace.GoldenRequestRequested, RequestedAt: ts(now)}

		if err := q.InsertGoldenRequest(ctx, ledgerdb.InsertGoldenRequestParams{ID: out.ID,
			RepositoryID: out.RepositoryID, Scope: out.Scope, OrganisationID: out.OrganisationID,
			RequestedByID: out.RequestedByID, RequestedBy: out.RequestedBy, Note: out.Note,
			RequestedAt: out.RequestedAt}); err != nil {
			return fmt.Errorf("alloc: record %s's golden request: %w", req.Scope, err)
		}

		return nil
	})

	return out, pending, err
}

// publishedOwnGoldenTx is a published golden of the repository, by GitHub's id and its name as a
// create matches one (workspacectl's newestGolden), or empty for none: a golden of a repository
// renamed since is not one a workspace of it starts from, so it answers no request either.
func publishedOwnGoldenTx(ctx context.Context, q state.ReadOps, repositoryID int64, scope string) (string, error) {
	published, err := q.ListPublishedGoldens(ctx)
	if err != nil {
		return "", fmt.Errorf("alloc: list the published goldens: %w", err)
	}

	for i := range published {
		if published[i].Kind == string(workspace.GoldenRepository) && published[i].RepositoryID == repositoryID &&
			strings.EqualFold(published[i].Scope, scope) {
			return published[i].ID, nil
		}
	}

	return "", nil
}

// HasOwnGolden says a repository, by GitHub's id and its name as a create matches it, has a
// published golden of its own now.
func (a *Allocator) HasOwnGolden(ctx context.Context, repositoryID int64, scope string) (bool, error) {
	var has bool

	err := a.db.View(ctx, func(tx querier) error {
		golden, err := publishedOwnGoldenTx(ctx, state.ReadQueries(tx), repositoryID, scope)
		has = golden != ""

		return err
	})

	return has, err
}

// GoldenRequest is one request by its id.
func (a *Allocator) GoldenRequest(ctx context.Context, id string) (workspace.GoldenRequest, error) {
	var out workspace.GoldenRequest

	err := a.db.View(ctx, func(tx querier) error {
		r, err := state.ReadQueries(tx).ReadGoldenRequest(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: %s", ErrGoldenRequestNotFound, id)
		case err != nil:
			return fmt.Errorf("alloc: read golden request %s: %w", id, err)
		}

		out = goldenRequestFrom(&r)

		return nil
	})

	return out, err
}

// GoldenRequests lists the open requests, or every one with includeClosed, newest first, at most
// limit.
func (a *Allocator) GoldenRequests(ctx context.Context, includeClosed bool, limit int) ([]workspace.GoldenRequest,
	error,
) {
	var out []workspace.GoldenRequest

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListGoldenRequests(ctx, ledgerdb.ListGoldenRequestsParams{
			IncludeClosed: boolInt(includeClosed), MaxRows: int64(max(limit, 1))})
		if err != nil {
			return fmt.Errorf("alloc: list golden requests: %w", err)
		}

		out = goldenRequestsFrom(rows)

		return nil
	})

	return out, err
}

// GoldenRequestsOf lists one person's requests by GitHub's id for them, newest first, at most
// limit.
func (a *Allocator) GoldenRequestsOf(ctx context.Context, requesterID int64, limit int) ([]workspace.GoldenRequest,
	error,
) {
	var out []workspace.GoldenRequest

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListGoldenRequestsOfRequester(ctx,
			ledgerdb.ListGoldenRequestsOfRequesterParams{RequestedByID: requesterID, MaxRows: int64(max(limit, 1))})
		if err != nil {
			return fmt.Errorf("alloc: list GitHub user %d's golden requests: %w", requesterID, err)
		}

		out = goldenRequestsFrom(rows)

		return nil
	})

	return out, err
}

// LatestGoldenRequest is a repository's open request, else its newest, by GitHub's id for it;
// false for none.
func (a *Allocator) LatestGoldenRequest(ctx context.Context, repositoryID int64) (workspace.GoldenRequest, bool,
	error,
) {
	var (
		out   workspace.GoldenRequest
		found bool
	)

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		rows, err := q.ReadOpenGoldenRequest(ctx, repositoryID)
		if err != nil {
			return fmt.Errorf("alloc: read repository %d's open golden request: %w", repositoryID, err)
		}

		if len(rows) == 0 {
			if rows, err = q.ReadLatestGoldenRequest(ctx, repositoryID); err != nil {
				return fmt.Errorf("alloc: read repository %d's newest golden request: %w", repositoryID, err)
			}
		}

		if len(rows) > 0 {
			out, found = goldenRequestFrom(&rows[0]), true
		}

		return nil
	})

	return out, found, err
}

// ApproveGoldenRequest approves a request by building the golden req describes, its builder placed
// and charged as RequestGoldenBuild's are, recorded IN THE SAME TRANSACTION that moves the request
// from requested to building, so an approval builds once whatever stops between the two. Refused,
// nothing written, when the request is not requested, names another repository than req, or its
// repository has a published golden of its own since.
func (a *Allocator) ApproveGoldenRequest(ctx context.Context, id string, req GoldenBuildRequest, by string,
) (workspace.Golden, error) {
	goldens, err := a.ApproveGoldenRequestSizes(ctx, id, []GoldenBuildRequest{req}, by)
	if err != nil {
		return workspace.Golden{}, err
	}

	return goldens[0], nil
}

// ApproveGoldenRequestSizes is ApproveGoldenRequest of a golden of each of reqs, one a size its
// repository declares (#519), ALL IN THE TRANSACTION THAT MOVES THE REQUEST: the request is answered
// by the first, and nothing is recorded unless every one is placed, so a size refused for room leaves
// the request requested, to be approved again whole.
func (a *Allocator) ApproveGoldenRequestSizes(ctx context.Context, id string, reqs []GoldenBuildRequest,
	by string,
) ([]workspace.Golden, error) {
	if len(reqs) == 0 {
		return nil, fmt.Errorf("%w: an approval builds at least one golden", ErrWorkspaceRefused)
	}

	for i := range reqs {
		if reqs[i].Kind != workspace.GoldenRepository || reqs[i].RepositoryID <= 0 || by == "" ||
			reqs[i].RepositoryID != reqs[0].RepositoryID {
			return nil, fmt.Errorf("%w: an approval builds one repository's goldens, named by GitHub's id, "+
				"and names who approved it", ErrWorkspaceRefused)
		}
	}

	req := reqs[0]

	goldens, _, err := a.requestGoldenBuilds(ctx, reqs, func(tx *sql.Tx, built []workspace.Golden) error {
		golden := built[0]
		q := state.WriteQueries(tx)

		r, err := q.ReadGoldenRequest(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: %s", ErrGoldenRequestNotFound, id)
		case err != nil:
			return fmt.Errorf("alloc: read golden request %s: %w", id, err)
		case r.RepositoryID != req.RepositoryID:
			return fmt.Errorf("%w: request %s is repository %d's, and the build is %d's", ErrWorkspaceRefused, id,
				r.RepositoryID, req.RepositoryID)
		}

		// A GOLDEN PUBLISHED SINCE, by an operator's own build say, answers the request: it is
		// closed by the settle, never built a second time.
		if other, err := publishedOwnGoldenTx(ctx, q, req.RepositoryID, r.Scope); err != nil {
			return err
		} else if other != "" {
			return fmt.Errorf("%w: %s has golden %s published since it was asked", ErrHasGolden, req.Scope, other)
		}

		rows, err := q.StartGoldenRequest(ctx, ledgerdb.StartGoldenRequestParams{ID: id, Image: golden.Image,
			Vcpu: int64(golden.VCPU), Memory: int64(golden.Memory), Network: golden.Network, GoldenID: golden.ID,
			DecidedBy: by, DecidedAt: golden.CreatedAt})
		if err != nil {
			return fmt.Errorf("alloc: approve golden request %s: %w", id, err)
		}

		if rows != 1 {
			return fmt.Errorf("%w: golden request %s is %s, not requested", ErrWorkspaceRefused, id, r.State)
		}

		return nil
	})

	return goldens, err
}

// RefuseGoldenRequest refuses a requested request, for reason, by an operator or a pre-approval's
// admission; false when it is no longer requested.
func (a *Allocator) RefuseGoldenRequest(ctx context.Context, id, by, reason string) (bool, error) {
	if by == "" || reason == "" {
		return false, fmt.Errorf("%w: a refusal names who refused and why", ErrWorkspaceRefused)
	}

	return a.closeGoldenRequest(ctx, id, workspace.GoldenRequestRequested, workspace.GoldenRequestRefused, by,
		boundDetail(reason))
}

// CancelGoldenRequest withdraws a requested request for its requester alone, by GitHub's id for
// them; another person's is answered as not found.
func (a *Allocator) CancelGoldenRequest(ctx context.Context, id string, requesterID int64) error {
	r, err := a.GoldenRequest(ctx, id)
	if err != nil {
		return err
	}

	if r.RequestedByID != requesterID {
		return fmt.Errorf("%w: %s", ErrGoldenRequestNotFound, id)
	}

	closed, err := a.closeGoldenRequest(ctx, id, workspace.GoldenRequestRequested, workspace.GoldenRequestCancelled,
		r.RequestedBy, "withdrawn by its requester")
	if err != nil {
		return err
	}

	if !closed {
		return fmt.Errorf("%w: golden request %s is %s, and only a request not yet decided is withdrawn",
			ErrWorkspaceRefused, id, r.State)
	}

	return nil
}

// SettleGoldenRequest records what became of a request once the ledger says: a building one by
// its golden (published, built; failed or ended before it published, failed), and a requested
// one answered by a golden of its repository published since (built). Anything else is left.
func (a *Allocator) SettleGoldenRequest(ctx context.Context, id string) (workspace.GoldenRequestState, error) {
	var settled workspace.GoldenRequestState

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		r, err := q.ReadGoldenRequest(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: read golden request %s: %w", id, err)
		}

		from := workspace.GoldenRequestState(r.State)

		var (
			to     workspace.GoldenRequestState
			detail string
		)

		switch from {
		case workspace.GoldenRequestRequested:
			other, err := publishedOwnGoldenTx(ctx, q, r.RepositoryID, r.Scope)
			if err != nil || other == "" {
				return err
			}

			to, detail = workspace.GoldenRequestBuilt, "answered by golden "+other+", published since it was asked"
		case workspace.GoldenRequestBuilding:
			golden, err := readGoldenTx(ctx, q, r.GoldenID)
			if err != nil {
				return err
			}

			switch {
			case golden.State == workspace.GoldenBuilding || golden.State == workspace.GoldenPublishing:
				return nil
			case golden.PublishedAt != "":
				to, detail = workspace.GoldenRequestBuilt, "golden "+golden.ID+" published"
			default:
				builder, err := readComputeTx(ctx, q, golden.BuilderCompute)
				if err != nil {
					return err
				}

				to, detail = workspace.GoldenRequestFailed, boundDetail(fmt.Sprintf("golden %s is %s: %s", golden.ID,
					golden.State, requesterDetail(&golden, &builder)))
			}
		default:
			return nil
		}

		rows, err := q.CloseGoldenRequest(ctx, ledgerdb.CloseGoldenRequestParams{ID: id, FromState: string(from),
			ToState: string(to), DecidedBy: "billet", DecidedAt: ts(a.now()), Detail: detail})
		if err != nil {
			return fmt.Errorf("alloc: settle golden request %s: %w", id, err)
		}

		if rows == 1 {
			settled = to
		}

		return nil
	})

	return settled, err
}

func (a *Allocator) closeGoldenRequest(ctx context.Context, id string, from, to workspace.GoldenRequestState,
	by, detail string,
) (bool, error) {
	var closed bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		rows, err := state.WriteQueries(tx).CloseGoldenRequest(ctx, ledgerdb.CloseGoldenRequestParams{ID: id,
			FromState: string(from), ToState: string(to), DecidedBy: by, DecidedAt: ts(a.now()), Detail: detail})
		if err != nil {
			return fmt.Errorf("alloc: close golden request %s: %w", id, err)
		}

		closed = rows == 1

		return nil
	})

	return closed, err
}

func goldenRequestsFrom(rows []ledgerdb.GoldenRequest) []workspace.GoldenRequest {
	out := make([]workspace.GoldenRequest, 0, len(rows))
	for i := range rows {
		out = append(out, goldenRequestFrom(&rows[i]))
	}

	return out
}

func goldenRequestFrom(r *ledgerdb.GoldenRequest) workspace.GoldenRequest {
	return workspace.GoldenRequest{
		ID: r.ID, RepositoryID: r.RepositoryID, Scope: r.Scope, OrganisationID: r.OrganisationID,
		RequestedByID: r.RequestedByID, RequestedBy: r.RequestedBy, Note: r.Note,
		State: workspace.GoldenRequestState(r.State), RequestedAt: r.RequestedAt, Image: r.Image, VCPU: int(r.Vcpu),
		Memory: config.ByteSize(r.Memory), Network: r.Network, GoldenID: r.GoldenID, DecidedBy: r.DecidedBy,
		DecidedAt: r.DecidedAt, Detail: r.Detail,
	}
}
