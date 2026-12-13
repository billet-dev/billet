package awssts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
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

// ARN is the role it acts as.
func (r *Role) ARN() string { return r.arn }

// THE CACHED CREDENTIAL IS NEVER RENDERED: fmt cannot reach an unexported field's own redaction,
// so the source says only which role it is, on every path.
func (r *Role) redacted() string { return "awssts.Role(" + r.arn + ", [redacted])" }

// String is the source without its credential.
func (r *Role) String() string { return r.redacted() }

// GoString is the source without its credential.
func (r *Role) GoString() string { return r.redacted() }

// LogValue is the source without its credential.
func (r *Role) LogValue() slog.Value { return slog.StringValue(r.redacted()) }

// Format is the source without its credential under every verb: one a Stringer does not answer
// (%d, %t) would otherwise print the struct's fields, its cached credential's among them.
func (r *Role) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, r.redacted()) } //nolint:errcheck // a formatter's writer reports nothing

// MarshalJSON is the source without its credential.
func (r *Role) MarshalJSON() ([]byte, error) { return json.Marshal(r.redacted()) }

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

	r.cached, r.expires = creds, expires

	return creds, nil
}
