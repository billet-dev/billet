package awssts

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awssig"
)

// roleRefreshMargin is how long before a role's credential expires it is asked for again, as
// awscreds refreshes an instance's.
const roleRefreshMargin = 5 * time.Minute

// Role is a credential source that acts as one role, assumed by the client's own credential:
// each credential is cached and asked for again a margin before it expires, one caller asking
// at a time. A failed ask is answered as it is and asked again by the next caller, never a
// stale credential answered in its place.
type Role struct {
	c        *Client
	arn      string
	session  string
	duration time.Duration

	mu      sync.Mutex
	cached  awssig.Credentials
	expires time.Time
	now     func() time.Time
}

// Role is a source of roleARN's credential under session's name, each lasting duration.
func (c *Client) Role(roleARN, session string, duration time.Duration) (*Role, error) {
	switch {
	case roleARN == "" || session == "":
		return nil, errors.New("awssts: a role's source names the role and its session")
	case duration < 15*time.Minute || duration > 12*time.Hour:
		// STS's own bounds on a session's duration.
		return nil, fmt.Errorf("awssts: a role's credential lasts 15 minutes to 12 hours, not %s", duration)
	}

	return &Role{c: c, arn: roleARN, session: session, duration: duration, now: time.Now}, nil
}

var _ awscreds.Source = (*Role)(nil)

// Credentials answers the role's credential, asking STS for a new one once the cached one is
// within the margin of its expiry.
func (r *Role) Credentials(ctx context.Context) (awssig.Credentials, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.expires.IsZero() && r.now().Add(roleRefreshMargin).Before(r.expires) {
		return r.cached, nil
	}

	creds, expires, err := r.c.AssumeRole(ctx, r.arn, r.session, "", r.duration)
	if err != nil {
		return awssig.Credentials{}, fmt.Errorf("awssts: assume %s: %w", r.arn, err)
	}

	if expires.IsZero() {
		return awssig.Credentials{}, fmt.Errorf("awssts: %s's credential came with no expiry", r.arn)
	}

	r.cached, r.expires = creds, expires

	return creds, nil
}
