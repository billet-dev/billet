package workspacectl

import (
	"context"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// GoldenAsk is a person's request for a repository's first golden (#1588): their login and,
// when positive, GitHub's id for them as their sign-in proved it, the repository and its
// organisation by name, and a note in their own words.
type GoldenAsk struct {
	Owner, Organisation, Repository, Note string
	OwnerID                               int64
}

// RequestGolden records a person's request for a repository's first golden once GitHub proves,
// by ids, that they may write it, as a create's owner is proved: the request recorded, or, with
// pending true, the one already open, answered as it is. A repository with a golden of its own,
// and a person or a repository past its bound for the day, are refused by the ledger in the
// transaction that would record it.
func (c *Requests) RequestGolden(ctx context.Context, ask GoldenAsk) (workspace.GoldenRequest, bool, error) {
	if c.cfg == nil {
		return workspace.GoldenRequest{}, false, ErrNotConfigured
	}

	if err := workspace.CheckOwner(ask.Owner, ask.Organisation, ask.Repository); err != nil {
		return workspace.GoldenRequest{}, false, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, err)
	}

	if len(ask.Note) > workspace.MaxGoldenRequestNote {
		return workspace.GoldenRequest{}, false, fmt.Errorf("%w: a note is at most %d bytes",
			alloc.ErrWorkspaceRefused, workspace.MaxGoldenRequestNote)
	}

	if c.access == nil {
		return workspace.GoldenRequest{}, false, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrNoWriteProof)
	}

	// BEFORE THE LEDGER IS TOUCHED: a proof asks GitHub, and every refusal, could-not-tell
	// included, records nothing.
	proved, err := c.access.ProveNewOwner(ctx, ask.Owner, ask.Organisation, ask.Repository)
	if err != nil {
		return workspace.GoldenRequest{}, false, fmt.Errorf("%w: %w: %s may not ask for a golden of %s: %w",
			alloc.ErrWorkspaceRefused, ErrNotProved, ask.Owner, ask.Repository, err)
	}

	if ask.OwnerID > 0 && proved.User != ask.OwnerID {
		return workspace.GoldenRequest{}, false, fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrNotTheOwner)
	}

	return c.alloc.RecordGoldenRequest(ctx, workspace.GoldenRequest{RepositoryID: proved.Repository,
		Scope: ask.Repository, OrganisationID: proved.Organisation, RequestedByID: proved.User,
		RequestedBy: ask.Owner, Note: ask.Note})
}

// goldenOutputProofBound bounds GitHub's proof before a failed build's output is read: a read
// that otherwise touches only the ledger never waits on a slow GitHub for longer.
const goldenOutputProofBound = 10 * time.Second

// GoldenBuildOutput is what a person's own failed request's golden build said, once GitHub
// proves again, by the ids the request recorded (the requester, the organisation, the
// repository), that they may write its repository: the output is that repository's commit's own,
// which a person who lost the repository since may not read. By ids, never names, so a rename
// since refuses nothing. A proof that refuses or cannot be had answers an error, nothing read.
func (c *Requests) GoldenBuildOutput(ctx context.Context, requesterID int64, r workspace.GoldenRequest) (string, error) {
	if c.access == nil {
		return "", ErrNoWriteProof
	}

	if r.GoldenID == "" || requesterID <= 0 || r.RequestedByID != requesterID || r.RepositoryID <= 0 {
		return "", ErrNotProved
	}

	proving, cancel := context.WithTimeout(ctx, goldenOutputProofBound)
	defer cancel()

	if err := c.access.ProveOwner(proving, r.Scope, alloc.ProvedOwner{User: r.RequestedByID,
		Organisation: r.OrganisationID, Repository: r.RepositoryID}); err != nil {
		return "", fmt.Errorf("%w: %w", ErrNotProved, err)
	}

	output, _, err := c.alloc.GoldenBuildOutput(ctx, r.GoldenID)

	return output, err
}

// GoldenRequestOf is a repository's open request for its first golden, else its newest, by
// GitHub's id for it, from the ledger alone; false for none.
func (c *Requests) GoldenRequestOf(ctx context.Context, repositoryID int64) (workspace.GoldenRequest, bool, error) {
	return c.alloc.LatestGoldenRequest(ctx, repositoryID)
}

// GoldenRequestsOf lists one person's requests by GitHub's id for them, newest first.
func (c *Requests) GoldenRequestsOf(ctx context.Context, requesterID int64, limit int) ([]workspace.GoldenRequest,
	error,
) {
	return c.alloc.GoldenRequestsOf(ctx, requesterID, limit)
}

// CancelGoldenRequest withdraws a request not yet decided, for its requester alone.
func (c *Requests) CancelGoldenRequest(ctx context.Context, id string, requesterID int64) error {
	return c.alloc.CancelGoldenRequest(ctx, id, requesterID)
}

// GoldenRequestOfRequester is one request for its requester alone; another's is not found.
func (c *Requests) GoldenRequestOfRequester(ctx context.Context, id string, requesterID int64,
) (workspace.GoldenRequest, error) {
	r, err := c.alloc.GoldenRequest(ctx, id)
	if err != nil {
		return workspace.GoldenRequest{}, err
	}

	if r.RequestedByID != requesterID {
		return workspace.GoldenRequest{}, fmt.Errorf("%w: %s", alloc.ErrGoldenRequestNotFound, id)
	}

	return r, nil
}

// ApproveGoldenRequest approves a request by building its repository's first goldens: every size its
// declaration declares (#519), or, where it declares none, one of req's shape; each of req's image,
// and req's network when it names one, admitted as an operator's build is (AdmitGoldenBuilds), its
// declaration read once at the default branch. The first is recorded with the request's move in one
// transaction (alloc.ApproveGoldenRequest), which refuses a repository that is not the request's by
// GitHub's id; each further size is recorded after it, a size refused for room said and the ones
// recorded before it standing. by names who approved it.
func ApproveGoldenRequest(ctx context.Context, cfg *config.WorkspacesConfig, access WriteAccess, a *alloc.Allocator,
	id string, req alloc.GoldenBuildRequest, by string,
) ([]workspace.Golden, error) {
	r, err := a.GoldenRequest(ctx, id)
	if err != nil {
		return nil, err
	}

	if r.State != workspace.GoldenRequestRequested {
		return nil, fmt.Errorf("%w: golden request %s is %s, not requested", alloc.ErrWorkspaceRefused,
			id, r.State)
	}

	req.Kind, req.Scope = workspace.GoldenRepository, r.Scope
	req.RequestedBy = fmt.Sprintf("%s, approving %s's request %s", by, r.RequestedBy, r.ID)

	admitted, err := AdmitGoldenBuilds(ctx, cfg, access, req, DeclarationRead{EverySize: true})
	if err != nil {
		return nil, err
	}

	// A NAME THAT NOW NAMES ANOTHER REPOSITORY is refused by the ledger, which holds the
	// admitted repository's id to the request's in the transaction that would build it.
	first, err := a.ApproveGoldenRequest(ctx, id, admitted[0], by)
	if err != nil {
		return nil, err
	}

	out := []workspace.Golden{first}
	for i := 1; i < len(admitted); i++ {
		more := &admitted[i]
		g, _, err := a.RequestGoldenBuild(ctx, *more)
		if err != nil {
			return out, fmt.Errorf("the golden of %d vCPU and %s: %w", more.VCPU, more.Memory, err)
		}
		out = append(out, g)
	}

	return out, nil
}
