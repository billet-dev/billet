package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// ErrEdgeTokenNotFound says no grant was minted for a token, a rotation replaced
// it, or it was forgotten past retention: either way the token names nobody.
var ErrEdgeTokenNotFound = errors.New("no such token")

// EdgeTokenEnd is why a grant ended before it expired.
type EdgeTokenEnd string

// The ways a grant ends early (#517). Expiry writes nothing: a grant past its
// expires_at is over whatever its row says.
const (
	// EdgeTokenRevoked is an operator's revocation, or its owner's, which pauses the schedules the
	// grant made or last changed (#1421).
	EdgeTokenRevoked EdgeTokenEnd = "revoked"
	// EdgeTokenClientRevoked is the client's own revocation of its token (RFC 7009), a sign-out such
	// as billet ws logout: an ordinary end, which pauses nothing (#1421).
	EdgeTokenClientRevoked EdgeTokenEnd = "client_revoked"
	// EdgeTokenRefreshReused is a refresh token a rotation had already replaced,
	// presented again: a replay or a client racing itself, never told apart.
	EdgeTokenRefreshReused EdgeTokenEnd = "refresh_reused"
	// EdgeTokenAccessLost is a person GitHub no longer signs in, or who now sees
	// nothing the deployment serves.
	EdgeTokenAccessLost EdgeTokenEnd = "access_lost"
	// EdgeTokenRefreshesSpent is a grant refreshed as often as one may be.
	EdgeTokenRefreshesSpent EdgeTokenEnd = "refreshes_spent"
)

// NewEdgeToken is a grant to write: its public id, the SHA-256 of the two tokens
// the client holds, which client for which resource and scope, whom it acts for
// and how long its refresh token lasts.
type NewEdgeToken struct {
	ID              string
	AccessHash      string
	AccessExpiresAt time.Time
	RefreshHash     string
	ClientID        string
	ClientName      string
	RedirectOrigin  string
	GrantType       string
	Resource        string
	Scope           string
	Subject         string
	SubjectID       string
	DisplayName     string
	CreatedAt       time.Time
	ExpiresAt       time.Time
	// ApprovedBy is the session whose approval the grant was made from.
	ApprovedBy string
}

// EdgeToken is one grant as the ledger holds it. EndedAt is zero while it stands;
// ExpiresAt bounds it and AccessExpiresAt its current access token.
type EdgeToken struct {
	ID              string
	AccessExpiresAt time.Time
	ClientID        string
	ClientName      string
	RedirectOrigin  string
	GrantType       string
	Resource        string
	Scope           string
	Subject         string
	SubjectID       string
	DisplayName     string
	CreatedAt       time.Time
	ExpiresAt       time.Time
	EndedAt         time.Time
	EndedReason     EdgeTokenEnd
}

// StandsAt says the grant authorises anything at now: not ended, not expired. A
// time the ledger could not parse is never standing.
func (t *EdgeToken) StandsAt(now time.Time) bool {
	return t.EndedAt.IsZero() && !t.ExpiresAt.IsZero() && now.Before(t.ExpiresAt)
}

// EndedEdgeToken is a grant that ended, and when.
type EndedEdgeToken struct {
	ID      string
	EndedAt time.Time
}

// CreateEdgeToken writes one grant, once the person's approval and the client's
// exchange were proved, outside this transaction.
func (a *Allocator) CreateEdgeToken(ctx context.Context, t NewEdgeToken, maxStanding int64) error {
	switch {
	case maxStanding <= 0:
		return errors.New("alloc: a token is written under a bound on its person's standing grants")
	case !edgeSessionID.MatchString(t.ID):
		return errors.New("alloc: a token's id is 32 lower-case hex digits")
	case !edgeSessionHash.MatchString(t.AccessHash) || !edgeSessionHash.MatchString(t.RefreshHash):
		return errors.New("alloc: a token keeps the SHA-256 of what the client holds, as 64 lower-case hex digits")
	case t.AccessHash == t.RefreshHash:
		return errors.New("alloc: a token's access and refresh tokens are two secrets")
	case t.ClientID == "" || t.GrantType == "" || t.Resource == "" || t.Scope == "" || t.Subject == "":
		return errors.New("alloc: a token names its client, grant, resource, scope and subject")
	case !positiveID(t.SubjectID):
		return errors.New("alloc: a token acts for a GitHub person, named by GitHub's numeric id")
	case t.CreatedAt.IsZero() || !t.ExpiresAt.After(t.CreatedAt) || !t.AccessExpiresAt.After(t.CreatedAt):
		return errors.New("alloc: a token expires after it was created")
	case !edgeSessionID.MatchString(t.ApprovedBy):
		return errors.New("alloc: a token names the session whose approval it was made from")
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		// THE APPROVING SESSION STANDS, ASKED IN THE TRANSACTION THAT WRITES: an
		// operator's revocation, or the session's expiry, committed before this
		// write leaves its approvals minting nothing, however long the edge takes
		// to hear of it.
		// THE LEDGER'S OWN NOW, read once the writer is held: a session that
		// expired while this write waited for it approves nothing.
		now := a.now()

		stands, err := q.EdgeSessionStands(ctx, ledgerdb.EdgeSessionStandsParams{
			SessionID: t.ApprovedBy, SubjectID: t.SubjectID, Now: ts(now),
		})
		if err != nil {
			return fmt.Errorf("alloc: read session %s: %w", t.ApprovedBy, err)
		}
		if stands == 0 {
			return fmt.Errorf("%w: session %s", ErrEdgeTokenApprovalEnded, t.ApprovedBy)
		}

		// COUNTED IN THE TRANSACTION THAT WRITES, so two approvals exchanged at
		// once cannot both pass a count of one short of the bound.
		standing, err := q.CountStandingEdgeTokensOf(ctx, ledgerdb.CountStandingEdgeTokensOfParams{
			SubjectID: t.SubjectID, Now: ts(now),
		})
		if err != nil {
			return fmt.Errorf("alloc: count the tokens of GitHub user %s: %w", t.SubjectID, err)
		}
		if standing >= maxStanding {
			return fmt.Errorf("%w: GitHub user %s holds %d", ErrTooManyEdgeTokens, t.SubjectID, standing)
		}

		if err := q.CreateEdgeToken(ctx, ledgerdb.CreateEdgeTokenParams{
			TokenID: t.ID, AccessHash: t.AccessHash, AccessExpiresAt: ts(t.AccessExpiresAt),
			RefreshHash: t.RefreshHash, ClientID: t.ClientID, ClientName: t.ClientName,
			RedirectOrigin: t.RedirectOrigin, GrantType: t.GrantType, Resource: t.Resource, Scope: t.Scope,
			Subject: t.Subject, SubjectID: t.SubjectID, DisplayName: t.DisplayName,
			CreatedAt: ts(t.CreatedAt), ExpiresAt: ts(t.ExpiresAt),
		}); err != nil {
			return fmt.Errorf("alloc: write a token: %w", err)
		}

		return nil
	})
}

// positiveID says s is a positive decimal integer, as GitHub's ids are.
func positiveID(s string) bool {
	n, err := strconv.ParseInt(s, 10, 64)

	return err == nil && n > 0 && strconv.FormatInt(n, 10) == s
}

// endedStamp is a written end as a time: one that was written and does not parse
// is still an end, at a time nobody can say.
func endedStamp(raw string) time.Time {
	t := parseStamp(raw)
	if raw != "" && t.IsZero() {
		return time.Unix(0, 0).UTC()
	}

	return t
}

// EdgeTokenByAccess reads the grant an access token's SHA-256 names.
// ErrEdgeTokenNotFound is no such grant; any other error is could-not-tell.
func (a *Allocator) EdgeTokenByAccess(ctx context.Context, accessHash string) (EdgeToken, error) {
	if !edgeSessionHash.MatchString(accessHash) {
		return EdgeToken{}, ErrEdgeTokenNotFound
	}

	var out EdgeToken

	err := a.db.View(ctx, func(q querier) error {
		r, err := state.ReadQueries(q).ReadEdgeTokenByAccess(ctx, accessHash)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrEdgeTokenNotFound
		case err != nil:
			return fmt.Errorf("alloc: read a token: %w", err)
		}

		out = edgeTokenFrom(ledgerdb.ReadEdgeTokenRow(r))

		return nil
	})

	return out, err
}

// EdgeToken reads one grant by its public id.
func (a *Allocator) EdgeToken(ctx context.Context, id string) (EdgeToken, error) {
	if !edgeSessionID.MatchString(id) {
		return EdgeToken{}, ErrEdgeTokenNotFound
	}

	var out EdgeToken

	err := a.db.View(ctx, func(q querier) error {
		r, err := state.ReadQueries(q).ReadEdgeToken(ctx, id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrEdgeTokenNotFound
		case err != nil:
			return fmt.Errorf("alloc: read token %s: %w", id, err)
		}

		out = edgeTokenFrom(r)

		return nil
	})

	return out, err
}

// EdgeTokenByRefresh reads the grant a refresh token's SHA-256 names, and whether
// it is the grant's current refresh token: false is one a rotation replaced,
// presented again, however many rotations ago.
func (a *Allocator) EdgeTokenByRefresh(ctx context.Context, refreshHash string) (EdgeToken, bool, error) {
	if !edgeSessionHash.MatchString(refreshHash) {
		return EdgeToken{}, false, ErrEdgeTokenNotFound
	}

	var (
		out     EdgeToken
		current bool
	)

	err := a.db.View(ctx, func(q querier) error {
		rq := state.ReadQueries(q)

		r, err := rq.ReadEdgeTokenByRefresh(ctx, refreshHash)
		switch {
		case err == nil:
			current, out = true, edgeTokenFrom(ledgerdb.ReadEdgeTokenRow(r))

			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: read a token: %w", err)
		}

		id, err := rq.ReadRetiredEdgeToken(ctx, refreshHash)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrEdgeTokenNotFound
		case err != nil:
			return fmt.Errorf("alloc: read a retired token: %w", err)
		}

		row, err := rq.ReadEdgeToken(ctx, id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrEdgeTokenNotFound
		case err != nil:
			return fmt.Errorf("alloc: read token %s: %w", id, err)
		}

		out = edgeTokenFrom(row)

		return nil
	})

	return out, current, err
}

func edgeTokenFrom(r ledgerdb.ReadEdgeTokenRow) EdgeToken {
	return EdgeToken{ID: r.TokenID, AccessExpiresAt: parseStamp(r.AccessExpiresAt), ClientID: r.ClientID,
		ClientName: r.ClientName, RedirectOrigin: r.RedirectOrigin, GrantType: r.GrantType, Resource: r.Resource,
		Scope: r.Scope, Subject: r.Subject, SubjectID: r.SubjectID, DisplayName: r.DisplayName,
		CreatedAt: parseStamp(r.CreatedAt), ExpiresAt: parseStamp(r.ExpiresAt), EndedAt: endedStamp(r.EndedAt),
		EndedReason: EdgeTokenEnd(r.EndedReason)}
}

// Rotation is one refresh's new tokens: the SHA-256 of each and when the new
// access token expires.
type Rotation struct {
	AccessHash      string
	AccessExpiresAt time.Time
	RefreshHash     string
	// MaxRotations is how many refresh tokens the grant's rotations may have
	// replaced before this one.
	MaxRotations int64
}

// ErrTooManyEdgeTokens is a grant refused because its person holds the bound of
// standing grants already; ErrEdgeTokenRotationsSpent a rotation refused because
// its grant was refreshed the bound of times already.
var (
	ErrTooManyEdgeTokens = errors.New("alloc: the person holds too many standing grants")
	// ErrEdgeTokenApprovalEnded is a grant refused because the session that
	// approved it no longer stands.
	ErrEdgeTokenApprovalEnded  = errors.New("alloc: the session that approved the grant has ended")
	ErrEdgeTokenRotationsSpent = errors.New("alloc: the grant was refreshed too many times")
)

// RotateEdgeToken replaces both tokens of a standing grant, fenced on the refresh
// token the client presented: it answers false when another rotation took that
// refresh token first, or the grant ended or expired meanwhile.
func (a *Allocator) RotateEdgeToken(ctx context.Context, id, presentedHash string, r Rotation, now time.Time,
) (bool, error) {
	switch {
	case r.MaxRotations <= 0:
		return false, errors.New("alloc: a rotation is made under a bound on its grant's rotations")
	case !edgeSessionID.MatchString(id):
		return false, nil
	case !edgeSessionHash.MatchString(presentedHash) || !edgeSessionHash.MatchString(r.AccessHash) ||
		!edgeSessionHash.MatchString(r.RefreshHash):
		return false, errors.New("alloc: a rotation keeps the SHA-256 of each token, as 64 lower-case hex digits")
	case r.AccessHash == r.RefreshHash || r.RefreshHash == presentedHash:
		return false, errors.New("alloc: a rotation's tokens are fresh, distinct secrets")
	}

	var rotated int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		n, err := q.RotateEdgeToken(ctx, ledgerdb.RotateEdgeTokenParams{
			AccessHash: r.AccessHash, AccessExpiresAt: ts(r.AccessExpiresAt), RefreshHash: r.RefreshHash,
			TokenID: id, Presented: presentedHash, Now: ts(now),
		})
		if err != nil {
			return fmt.Errorf("alloc: rotate token %s: %w", id, err)
		}
		rotated = n

		// EVERY ROTATION KEEPS A ROW, so a grant refreshed without end would grow
		// the ledger without end: past the bound it is spent, and its person
		// approves the client again. Asked only of a rotation that would happen, so
		// a refresh token another rotation spent is a replay, never a spent grant;
		// the error rolls the rotation back.
		if n > 0 {
			retired, err := q.CountRetiredEdgeTokensOf(ctx, id)
			if err != nil {
				return fmt.Errorf("alloc: count token %s's rotations: %w", id, err)
			}
			if retired >= r.MaxRotations {
				return fmt.Errorf("%w: token %s was refreshed %d times", ErrEdgeTokenRotationsSpent, id, retired)
			}
		}

		// THE REPLACED REFRESH TOKEN IS KEPT, in the same transaction, so a client
		// presenting it again, however many rotations later, ends the grant.
		if n > 0 {
			if err := q.RetireEdgeToken(ctx, ledgerdb.RetireEdgeTokenParams{RefreshHash: presentedHash,
				TokenID: id}); err != nil {
				return fmt.Errorf("alloc: retire token %s's refresh token: %w", id, err)
			}
		}

		return nil
	})

	return err == nil && rotated > 0, err
}

// EndEdgeToken ends one grant now, once, saying why and who; it answers whether
// this call ended it.
func (a *Allocator) EndEdgeToken(ctx context.Context, id string, why EdgeTokenEnd, by string) (bool, error) {
	ended, _, err := a.endEdgeToken(ctx, id, why, by)

	return ended, err
}

// RevokeEdgeToken revokes one grant (#1421): whether this call ended it, and how many schedules it
// paused, which a grant ended before is revoked for all the same.
func (a *Allocator) RevokeEdgeToken(ctx context.Context, id, by string) (bool, []string, error) {
	return a.endEdgeToken(ctx, id, EdgeTokenRevoked, by)
}

func (a *Allocator) endEdgeToken(ctx context.Context, id string, why EdgeTokenEnd, by string) (bool, []string, error) {
	if !edgeSessionID.MatchString(id) {
		return false, nil, nil
	}

	var (
		ended  int64
		paused []string
	)

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q, now := state.WriteQueries(tx), a.now()

		n, err := q.EndEdgeToken(ctx, ledgerdb.EndEdgeTokenParams{
			EndedAt: ts(now), EndedReason: string(why), EndedBy: by, TokenID: id,
		})
		if err != nil {
			return fmt.Errorf("alloc: end token %s: %w", id, err)
		}
		ended = n

		// WHETHER OR NOT THIS CALL ENDED IT (#1421): a grant that ended ordinarily first is revoked
		// all the same. A refresh token presented again pauses only where it ends a grant that stood: a
		// client's own sign-out racing its refresh, or a stale client long after, is no theft.
		if !why.pausesSchedules() || why == EdgeTokenRefreshReused && n == 0 {
			return nil
		}

		paused, err = pauseSchedulesOf(ctx, q, now, schedule.TokenCredential(id))

		return err
	})

	return ended > 0, paused, err
}

// EndEdgeTokensOf ends every standing grant of one person by the login a session
// records, and answers how many.
func (a *Allocator) EndEdgeTokensOf(ctx context.Context, subject string, why EdgeTokenEnd, by string,
) (int64, error) {
	ended, _, err := a.endEdgeTokensOf(ctx, subject, why, by)

	return ended, err
}

// RevokeEdgeTokensOf revokes every grant of one person by their login (#1421): how many standing ones
// it ended, and how many schedules it paused, those of grants ended before among them.
func (a *Allocator) RevokeEdgeTokensOf(ctx context.Context, subject, by string) (int64, []string, error) {
	return a.endEdgeTokensOf(ctx, subject, EdgeTokenRevoked, by)
}

func (a *Allocator) endEdgeTokensOf(ctx context.Context, subject string, why EdgeTokenEnd, by string,
) (int64, []string, error) {
	if subject == "" {
		return 0, nil, errors.New("alloc: ending a person's tokens names the person")
	}

	var (
		ended  int64
		paused []string
	)

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q, now := state.WriteQueries(tx), a.now()

		n, err := q.EndEdgeTokensOfSubject(ctx, ledgerdb.EndEdgeTokensOfSubjectParams{
			EndedAt: ts(now), EndedReason: string(why), EndedBy: by, Subject: subject,
		})
		if err != nil {
			return fmt.Errorf("alloc: end the tokens of %s: %w", subject, err)
		}
		ended = n

		if !why.pausesSchedules() {
			return nil
		}

		ids, err := q.ListEdgeTokenIDsOfSubject(ctx, subject)
		if err != nil {
			return fmt.Errorf("alloc: read the tokens of %s: %w", subject, err)
		}

		paused, err = pauseSchedulesOfTokens(ctx, q, now, ids)

		return err
	})

	return ended, paused, err
}

// EndEdgeTokensOfID ends every standing grant of one person by GitHub's id for
// them made at or before madeBy, and answers how many.
func (a *Allocator) EndEdgeTokensOfID(ctx context.Context, subjectID string, madeBy time.Time, why EdgeTokenEnd,
	by string,
) (int64, error) {
	if !positiveID(subjectID) {
		return 0, errors.New("alloc: ending a person's tokens by id names GitHub's numeric id")
	}

	var ended int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q, now := state.WriteQueries(tx), a.now()

		n, err := q.EndEdgeTokensOfSubjectID(ctx, ledgerdb.EndEdgeTokensOfSubjectIDParams{
			EndedAt: ts(now), EndedReason: string(why), EndedBy: by, SubjectID: subjectID, MadeBy: ts(madeBy),
		})
		if err != nil {
			return fmt.Errorf("alloc: end the tokens of GitHub user %s: %w", subjectID, err)
		}
		ended = n

		if !why.pausesSchedules() {
			return nil
		}

		ids, err := q.ListEdgeTokenIDsOfSubjectID(ctx, ledgerdb.ListEdgeTokenIDsOfSubjectIDParams{
			SubjectID: subjectID, MadeBy: ts(madeBy),
		})
		if err != nil {
			return fmt.Errorf("alloc: read the tokens of GitHub user %s: %w", subjectID, err)
		}

		_, err = pauseSchedulesOfTokens(ctx, q, now, ids)

		return err
	})

	return ended, err
}

// EndAllEdgeTokens ends every standing grant, and answers how many.
func (a *Allocator) EndAllEdgeTokens(ctx context.Context, why EdgeTokenEnd, by string) (int64, error) {
	ended, _, err := a.endAllEdgeTokens(ctx, why, by)

	return ended, err
}

// RevokeAllEdgeTokens revokes every grant (#1421): how many standing ones it ended, and how many
// schedules any grant made or last changed it paused.
func (a *Allocator) RevokeAllEdgeTokens(ctx context.Context, by string) (int64, []string, error) {
	return a.endAllEdgeTokens(ctx, EdgeTokenRevoked, by)
}

func (a *Allocator) endAllEdgeTokens(ctx context.Context, why EdgeTokenEnd, by string) (int64, []string, error) {
	var (
		ended  int64
		paused []string
	)

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q, now := state.WriteQueries(tx), a.now()

		n, err := q.EndAllEdgeTokens(ctx, ledgerdb.EndAllEdgeTokensParams{
			EndedAt: ts(now), EndedReason: string(why), EndedBy: by,
		})
		if err != nil {
			return fmt.Errorf("alloc: end every token: %w", err)
		}
		ended = n

		if !why.pausesSchedules() {
			return nil
		}

		paused, err = pauseSchedulesOfKind(ctx, q, now, schedule.TokenCredentials)

		return err
	})

	return ended, paused, err
}

// EdgeTokens is the grants standing at now, newest first, at most limit.
func (a *Allocator) EdgeTokens(ctx context.Context, now time.Time, limit int) ([]EdgeToken, error) {
	if limit <= 0 {
		return nil, errors.New("alloc: a list of tokens holds at least one")
	}

	var out []EdgeToken

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListEdgeTokens(ctx, ledgerdb.ListEdgeTokensParams{
			Now: ts(now), MaxRows: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list the tokens: %w", err)
		}

		out = make([]EdgeToken, 0, len(rows))
		for i := range rows {
			r := &rows[i]
			out = append(out, EdgeToken{ID: r.TokenID, ClientID: r.ClientID, ClientName: r.ClientName,
				RedirectOrigin: r.RedirectOrigin, GrantType: r.GrantType, Resource: r.Resource, Scope: r.Scope,
				Subject: r.Subject, SubjectID: r.SubjectID, DisplayName: r.DisplayName,
				CreatedAt: parseStamp(r.CreatedAt), ExpiresAt: parseStamp(r.ExpiresAt)})
		}

		return nil
	})

	return out, err
}

// EdgeTokensWithPrefix is the ids of at most two grants standing at now whose id
// starts with prefix.
func (a *Allocator) EdgeTokensWithPrefix(ctx context.Context, now time.Time, prefix string) ([]string, error) {
	if prefix == "" {
		return nil, errors.New("alloc: an empty prefix names every token")
	}

	var out []string

	err := a.db.View(ctx, func(q querier) error {
		ids, err := state.ReadQueries(q).ListEdgeTokensWithPrefix(ctx, ledgerdb.ListEdgeTokensWithPrefixParams{
			Now: ts(now), Prefix: prefix,
		})
		if err != nil {
			return fmt.Errorf("alloc: find the tokens whose id starts with %s: %w", prefix, err)
		}
		out = ids

		return nil
	})

	return out, err
}

// EdgeTokensEndedSince is the grants ended after the cursor (since, afterID),
// oldest first, at most limit, as EdgeSessionsEndedSince pages.
func (a *Allocator) EdgeTokensEndedSince(ctx context.Context, since time.Time, afterID string, limit int,
) ([]EndedEdgeToken, error) {
	if limit <= 0 {
		return nil, errors.New("alloc: a list of ended tokens holds at least one")
	}

	var out []EndedEdgeToken

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListEdgeTokensEndedSince(ctx, ledgerdb.ListEdgeTokensEndedSinceParams{
			Since: ts(since), AfterID: afterID, MaxRows: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list the tokens ended since %s: %w", ts(since), err)
		}

		out = make([]EndedEdgeToken, 0, len(rows))
		for _, r := range rows {
			out = append(out, EndedEdgeToken{ID: r.TokenID, EndedAt: parseStamp(r.EndedAt)})
		}

		return nil
	})

	return out, err
}

// ForgetEdgeTokensBefore deletes the grants that expired or ended before before,
// and answers how many.
func (a *Allocator) ForgetEdgeTokensBefore(ctx context.Context, before time.Time) (int64, error) {
	var forgot int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		n, err := q.DeleteEdgeTokensBefore(ctx, ts(before))
		if err != nil {
			return fmt.Errorf("alloc: forget the tokens that ended before %s: %w", ts(before), err)
		}
		forgot = n

		if _, err := q.DeleteRetiredEdgeTokensOfNoGrant(ctx); err != nil {
			return fmt.Errorf("alloc: forget the retired tokens of forgotten grants: %w", err)
		}

		return nil
	})

	return forgot, err
}

// pausesSchedules says an end of why is a revocation, or a reused refresh token, a sign the grant was
// stolen (or its client racing itself, which fails safe), either of which pauses every schedule the
// grant made or last changed (#1421):
// never its client's own revocation, an expiry, its refreshes spent or its person's access lost,
// each an ordinary end.
func (why EdgeTokenEnd) pausesSchedules() bool {
	return why == EdgeTokenRevoked || why == EdgeTokenRefreshReused
}

// pauseSchedulesOfTokens pauses the schedules each of the grants ids made or last changed.
func pauseSchedulesOfTokens(ctx context.Context, q state.WriteOps, now time.Time, ids []string) ([]string,
	error,
) {
	credentials := make([]string, len(ids))
	for i, id := range ids {
		credentials[i] = schedule.TokenCredential(id)
	}

	return pauseSchedulesOf(ctx, q, now, credentials...)
}
