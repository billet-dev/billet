package scaleset

import (
	"context"
	"fmt"

	billetgithub "github.com/billet-dev/billet/internal/github"
)

var _ billetgithub.NameIdentities = (*Client)(nil)

// RepositoryIdentity reads GitHub's ids for the repository owner/repository names now, through the
// target's App client, following no redirect (#519).
func (c *Client) RepositoryIdentity(ctx context.Context, owner, repository string,
) (billetgithub.VisibleRepository, error) {
	reader, ok := c.policy.(billetgithub.NameIdentities)
	if c.policy == nil || !ok {
		return billetgithub.VisibleRepository{}, fmt.Errorf("scaleset: %w", billetgithub.ErrRunEvidenceUnavailable)
	}

	return reader.RepositoryIdentity(ctx, owner, repository)
}

// OwnerIdentity reads GitHub's id for the account login names now, through the target's App client,
// following no redirect (#519).
func (c *Client) OwnerIdentity(ctx context.Context, login string) (int64, error) {
	reader, ok := c.policy.(billetgithub.NameIdentities)
	if c.policy == nil || !ok {
		return 0, fmt.Errorf("scaleset: %w", billetgithub.ErrRunEvidenceUnavailable)
	}

	return reader.OwnerIdentity(ctx, login)
}

var _ billetgithub.PermissionsByID = (*Client)(nil)

// RepositoryPermissionByID reads an account's permission on a repository by GitHub's ids, through the
// target's App client (#519).
func (c *Client) RepositoryPermissionByID(ctx context.Context, repositoryID int64, login string, userID int64,
) (string, error) {
	reader, ok := c.policy.(billetgithub.PermissionsByID)
	if c.policy == nil || !ok {
		return "", fmt.Errorf("scaleset: %w", billetgithub.ErrRunEvidenceUnavailable)
	}

	return reader.RepositoryPermissionByID(ctx, repositoryID, login, userID)
}
