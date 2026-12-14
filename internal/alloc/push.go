package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// WEB PUSH (#519): the deployment's VAPID key, the devices people subscribed, and what the controller last
// observed of each running workspace's agent. The ledger keeps every key and subscription sealed, as its
// caller sealed them, and decodes none of it.

// MaxPushSubscriptions bounds the devices one person holds subscribed.
const MaxPushSubscriptions = 10

// ErrNoPushKey is a deployment that has made no VAPID key yet.
var ErrNoPushKey = errors.New("alloc: the deployment has no VAPID key yet")

// ErrPushSessionEnded is a subscription made from a session that no longer stands for its owner: ended,
// expired, or linked to another GitHub account since the request was authenticated.
var ErrPushSessionEnded = errors.New("alloc: the session a device subscribes from no longer stands")

// ErrTooManyPushSubscriptions is a person past MaxPushSubscriptions devices.
var ErrTooManyPushSubscriptions = fmt.Errorf("alloc: a person holds at most %d devices subscribed",
	MaxPushSubscriptions)

// PushKey is the deployment's VAPID key as the ledger keeps it: its private scalar sealed under the data key
// it names, and its public half, base64url.
type PushKey struct {
	DataKeyID     string
	SealedPrivate string
	Public        string
	CreatedAt     string
}

// PushVAPIDKey is the deployment's VAPID key, or ErrNoPushKey.
func (a *Allocator) PushVAPIDKey(ctx context.Context) (PushKey, error) {
	var out PushKey

	err := a.db.View(ctx, func(q querier) error {
		row, err := state.ReadQueries(q).ReadPushVAPIDKey(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoPushKey
		}
		if err != nil {
			return fmt.Errorf("alloc: read the VAPID key: %w", err)
		}
		out = PushKey{DataKeyID: row.DataKeyID, SealedPrivate: row.SealedPrivate, Public: row.PublicKey,
			CreatedAt: row.CreatedAt}

		return nil
	})

	return out, err
}

// RecordPushVAPIDKey keeps k as the deployment's VAPID key unless one is kept already, and answers the one
// kept: the first writer's, whoever wrote it.
func (a *Allocator) RecordPushVAPIDKey(ctx context.Context, k PushKey) (PushKey, error) {
	if k.DataKeyID == "" || k.SealedPrivate == "" || k.Public == "" {
		return PushKey{}, errors.New("alloc: a VAPID key names its data key, its sealed scalar and its public half")
	}

	var out PushKey

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).RecordPushVAPIDKey(ctx, ledgerdb.RecordPushVAPIDKeyParams{
			DataKeyID: k.DataKeyID, SealedPrivate: k.SealedPrivate, PublicKey: k.Public, CreatedAt: ts(a.now()),
		}); err != nil {
			return fmt.Errorf("alloc: record the VAPID key: %w", err)
		}
		row, err := state.ReadQueries(tx).ReadPushVAPIDKey(ctx)
		if err != nil {
			return fmt.Errorf("alloc: read the VAPID key back: %w", err)
		}
		out = PushKey{DataKeyID: row.DataKeyID, SealedPrivate: row.SealedPrivate, Public: row.PublicKey,
			CreatedAt: row.CreatedAt}

		return nil
	})

	return out, err
}

// PushSubscription is one device a person subscribed, as the ledger keeps it: its endpoint and keys sealed
// together under the person's data key, the endpoint's hash, the closed word for its push service, and the
// session that made it.
type PushSubscription struct {
	ID           string
	OwnerID      int64
	SessionID    string
	EndpointHash string
	Service      string
	DataKeyID    string
	Sealed       string
	CreatedAt    string
}

// RecordPushSubscription keeps a device a person subscribed, or replaces the one the same device subscribed
// before; a device past the person's MaxPushSubscriptions is refused, ErrTooManyPushSubscriptions. It answers
// the row's id and whether s was written: a device that subscribed before under another id is answered that
// id with nothing written, since s was sealed for its own id, and its caller seals again for the row's. Its
// session must stand for its owner (else ErrPushSessionEnded); the same device's row of another person goes;
// and a person with no standing subscription that counts (counts, the edge's rule for a session's link)
// starts from a fresh look at their workspaces.
func (a *Allocator) RecordPushSubscription(ctx context.Context, s PushSubscription, counts func(PushSession) bool,
) (string, bool, error) {
	if s.ID == "" || s.OwnerID <= 0 || s.SessionID == "" || s.EndpointHash == "" || s.Service == "" ||
		s.DataKeyID == "" || s.Sealed == "" {
		return "", false, errors.New("alloc: a push subscription names its id, its owner, its session, its " +
			"endpoint's hash, its service, its data key and its sealed value")
	}

	var (
		id      = s.ID
		written bool
	)

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		read, write := state.ReadQueries(tx), state.WriteQueries(tx)
		now := a.now()

		// THE SESSION IT IS MADE FROM STILL STANDS FOR ITS OWNER, read in the write: a request held up while
		// its session was signed out never replaces what a later session registered.
		if _, err := read.ReadStandingPushSession(ctx, ledgerdb.ReadStandingPushSessionParams{
			SessionID: s.SessionID, Now: ts(now), SubjectID: strconv.FormatInt(s.OwnerID, 10), LinkedID: s.OwnerID,
		}); errors.Is(err, sql.ErrNoRows) {
			return ErrPushSessionEnded
		} else if err != nil {
			return fmt.Errorf("alloc: read the subscribing session: %w", err)
		}

		earlier, err := read.ReadPushSubscriptionByEndpoint(ctx, ledgerdb.ReadPushSubscriptionByEndpointParams{
			OwnerID: s.OwnerID, EndpointHash: s.EndpointHash})
		if err == nil && earlier != s.ID {
			// THE SAME DEVICE SUBSCRIBED BEFORE UNDER ANOTHER ID: nothing is written, since s is sealed for
			// its own id and would not open as the row's.
			id = earlier

			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("alloc: read a person's subscription: %w", err)
		}
		replacing := err == nil

		sessions, err := read.ListStandingPushSessions(ctx, ledgerdb.ListStandingPushSessionsParams{
			OwnerID: s.OwnerID, Now: ts(now)})
		if err != nil {
			return fmt.Errorf("alloc: read a person's standing subscriptions: %w", err)
		}
		standing := 0
		for _, ss := range sessions {
			if counts(PushSession{Kind: ss.Kind, Issuer: ss.Issuer}) {
				standing++
			}
		}

		if replacing {
			n, err := write.ReplacePushSubscription(ctx, ledgerdb.ReplacePushSubscriptionParams{
				SessionID: s.SessionID, Service: s.Service, DataKeyID: s.DataKeyID, Sealed: s.Sealed,
				CreatedAt: ts(a.now()), SubscriptionID: s.ID, OwnerID: s.OwnerID, EndpointHash: s.EndpointHash})
			if err != nil {
				return fmt.Errorf("alloc: replace a push subscription: %w", err)
			}
			if written = n == 1; !written {
				return nil
			}
		} else {
			held, err := read.CountPushSubscriptions(ctx, s.OwnerID)
			if err != nil {
				return fmt.Errorf("alloc: count a person's subscriptions: %w", err)
			}
			if held >= MaxPushSubscriptions {
				return ErrTooManyPushSubscriptions
			}
			if err := write.InsertPushSubscription(ctx, ledgerdb.InsertPushSubscriptionParams{
				SubscriptionID: s.ID, OwnerID: s.OwnerID, SessionID: s.SessionID, EndpointHash: s.EndpointHash,
				Service: s.Service, DataKeyID: s.DataKeyID, Sealed: s.Sealed, CreatedAt: ts(now),
			}); err != nil {
				return fmt.Errorf("alloc: record a push subscription: %w", err)
			}
			written = true
		}

		// ONE DEVICE IS ONE PERSON'S AT A TIME: a browser that switched accounts and subscribed again is
		// no longer sent the first person's names.
		if _, err := write.DeleteOtherOwnersPushSubscription(ctx, ledgerdb.DeleteOtherOwnersPushSubscriptionParams{
			EndpointHash: s.EndpointHash, OwnerID: s.OwnerID}); err != nil {
			return fmt.Errorf("alloc: drop another person's subscription of the device: %w", err)
		}

		// A PERSON'S FIRST STANDING DEVICE STARTS FROM A FRESH LOOK: what was owed while they held none is
		// never sent to a device that subscribed after it.
		if standing == 0 {
			if _, err := write.ResetPushNotifiedOfOwner(ctx, s.OwnerID); err != nil {
				return fmt.Errorf("alloc: reset what was observed of the person's workspaces: %w", err)
			}
		}

		return nil
	})

	return id, written, err
}

// PushSubscriptionByEndpoint is the id of a person's subscription of one endpoint, by its hash, and whether
// they hold one.
func (a *Allocator) PushSubscriptionByEndpoint(ctx context.Context, ownerID int64, endpointHash string,
) (string, bool, error) {
	var (
		id    string
		found bool
	)

	err := a.db.View(ctx, func(q querier) error {
		got, err := state.ReadQueries(q).ReadPushSubscriptionByEndpoint(ctx,
			ledgerdb.ReadPushSubscriptionByEndpointParams{OwnerID: ownerID, EndpointHash: endpointHash})
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("alloc: read a person's subscription: %w", err)
		}
		id, found = got, true

		return nil
	})

	return id, found, err
}

// PushDevice is one of a person's subscribed devices as they see it: never its keys.
type PushDevice struct {
	ID        string
	Service   string
	CreatedAt string
	SessionID string
}

// PushDevices are a person's subscribed devices, newest first.
func (a *Allocator) PushDevices(ctx context.Context, ownerID int64) ([]PushDevice, error) {
	var out []PushDevice

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListPushSubscriptions(ctx, ownerID)
		if err != nil {
			return fmt.Errorf("alloc: list a person's subscriptions: %w", err)
		}
		out = make([]PushDevice, 0, len(rows))
		for _, r := range rows {
			out = append(out, PushDevice{ID: r.SubscriptionID, Service: r.Service, CreatedAt: r.CreatedAt,
				SessionID: r.SessionID})
		}

		return nil
	})

	return out, err
}

// SealedPushSubscription is one subscription to send to, sealed under the data key it names, and when the
// session that made it expires.
type SealedPushSubscription struct {
	ID        string
	DataKeyID string
	Sealed    string
	Expires   time.Time
	// Session is the kind and issuer of the session it was made from.
	Session PushSession
}

// PushSession is a standing subscription's session's kind and issuer, which the caller holds to the edge's
// configuration: whether an issuer's link to a GitHub account counts is not the ledger's to say.
type PushSession struct {
	Kind   string
	Issuer string
}

// LivePushSubscriptions are a person's subscriptions whose session stands at now: not ended and not expired.
func (a *Allocator) LivePushSubscriptions(ctx context.Context, ownerID int64, now time.Time,
) ([]SealedPushSubscription, error) {
	var out []SealedPushSubscription

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListLivePushSubscriptions(ctx, ledgerdb.ListLivePushSubscriptionsParams{
			OwnerID: ownerID, Now: ts(now)})
		if err != nil {
			return fmt.Errorf("alloc: list a person's live subscriptions: %w", err)
		}
		out = make([]SealedPushSubscription, 0, len(rows))
		for _, r := range rows {
			expires, err := time.Parse(time.RFC3339Nano, r.ExpiresAt)
			if err != nil {
				return fmt.Errorf("alloc: subscription %s's session's expiry is not a time", r.SubscriptionID)
			}
			out = append(out, SealedPushSubscription{ID: r.SubscriptionID, DataKeyID: r.DataKeyID, Sealed: r.Sealed,
				Expires: expires, Session: PushSession{Kind: r.Kind, Issuer: r.Issuer}})
		}

		return nil
	})

	return out, err
}

// PushSubscriptionStands says one subscription, as it was sealed, still stands at now: its session not ended
// or expired and still its owner's. The notifier asks it again just before each send.
func (a *Allocator) PushSubscriptionStands(ctx context.Context, id, sealed string, now time.Time,
) (PushSession, bool, error) {
	var (
		session PushSession
		stands  bool
	)

	err := a.db.View(ctx, func(q querier) error {
		row, err := state.ReadQueries(q).PushSubscriptionStands(ctx, ledgerdb.PushSubscriptionStandsParams{
			SubscriptionID: id, Sealed: sealed, Now: ts(now)})
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("alloc: ask whether a subscription stands: %w", err)
		}
		session, stands = PushSession{Kind: row.Kind, Issuer: row.Issuer}, true

		return nil
	})

	return session, stands, err
}

// DeletePushSubscription removes one of a person's devices, asked from sessionID, and says whether it was
// theirs to remove; a session that no longer stands for them is ErrPushSessionEnded.
func (a *Allocator) DeletePushSubscription(ctx context.Context, ownerID int64, sessionID, id string) (bool, error) {
	var n int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		// THE SESSION ASKING STILL STANDS FOR THE OWNER, read in the write: a request held up while its session
		// was revoked removes nothing.
		if _, err := state.ReadQueries(tx).ReadStandingPushSession(ctx, ledgerdb.ReadStandingPushSessionParams{
			SessionID: sessionID, Now: ts(a.now()), SubjectID: strconv.FormatInt(ownerID, 10), LinkedID: ownerID,
		}); errors.Is(err, sql.ErrNoRows) {
			return ErrPushSessionEnded
		} else if err != nil {
			return fmt.Errorf("alloc: read the removing session: %w", err)
		}

		var err error
		n, err = state.WriteQueries(tx).DeletePushSubscription(ctx, ledgerdb.DeletePushSubscriptionParams{
			OwnerID: ownerID, SubscriptionID: id})
		if err != nil {
			return fmt.Errorf("alloc: remove a push subscription: %w", err)
		}

		return nil
	})

	return n > 0, err
}

// ForgetPushSubscription removes a subscription its push service said is gone, as it was sealed when it was
// sent to: one its device replaced since is another.
func (a *Allocator) ForgetPushSubscription(ctx context.Context, id, sealed string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).ForgetPushSubscription(ctx, ledgerdb.ForgetPushSubscriptionParams{
			SubscriptionID: id, Sealed: sealed}); err != nil {
			return fmt.Errorf("alloc: forget a push subscription: %w", err)
		}

		return nil
	})
}

// SweepPush removes the subscriptions whose session no longer stands at now, and what the notifier observed
// of workspaces no longer running, and answers how many of each.
func (a *Allocator) SweepPush(ctx context.Context, now time.Time) (int64, int64, error) {
	var subs, observed int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		w := state.WriteQueries(tx)

		var err error
		if subs, err = w.DeleteStalePushSubscriptions(ctx, ts(now)); err != nil {
			return fmt.Errorf("alloc: sweep push subscriptions: %w", err)
		}
		if observed, err = w.DeleteStalePushNotified(ctx, ts(now)); err != nil {
			return fmt.Errorf("alloc: sweep what the notifier observed: %w", err)
		}

		return nil
	})

	return subs, observed, err
}

// PushWorkspace is a running workspace whose owner holds a live subscription: what the notifier reads the
// agent of.
type PushWorkspace struct {
	ID             string
	OwnerID        int64
	Name           string
	CurrentCompute string
}

// PushWorkspaces are up to limit running workspaces, by id after after, whose owner holds a subscription that
// stands at now.
func (a *Allocator) PushWorkspaces(ctx context.Context, now time.Time, after string, limit int,
) ([]PushWorkspace, error) {
	var out []PushWorkspace

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListPushWorkspaces(ctx, ledgerdb.ListPushWorkspacesParams{AfterID: after,
			Now: ts(now), MaxRows: int64(limit)})
		if err != nil {
			return fmt.Errorf("alloc: list the workspaces to notify about: %w", err)
		}
		out = make([]PushWorkspace, 0, len(rows))
		for _, r := range rows {
			out = append(out, PushWorkspace{ID: r.ID, OwnerID: r.OwnerID, Name: r.Name,
				CurrentCompute: r.CurrentCompute})
		}

		return nil
	})

	return out, err
}

// PushObservation is what the notifier last observed of a workspace's agent, on which compute and by which
// run of the notifier, the event owed once a minute has passed since its last push, and when it last pushed
// (zero for never).
type PushObservation struct {
	WorkspaceID string
	ComputeID   string
	Run         string
	Observed    string
	Pending     string
	PushedAt    time.Time
	// Pushing says a push is sent of this observation: its time is the writer's, in the write that keeps
	// it, so the minute counts from when the push could go, not from a read the write waited behind.
	Pushing bool
}

// PushObserved is what the notifier last observed of ws's agent, and whether it has observed it at all.
func (a *Allocator) PushObserved(ctx context.Context, ws string) (PushObservation, bool, error) {
	var (
		out   PushObservation
		found bool
	)

	err := a.db.View(ctx, func(q querier) error {
		row, err := state.ReadQueries(q).ReadPushNotified(ctx, ws)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("alloc: read what the notifier observed: %w", err)
		}
		out = PushObservation{WorkspaceID: row.WorkspaceID, ComputeID: row.ComputeID, Run: row.Run,
			Observed: row.Observed, Pending: row.Pending}
		if row.PushedAt != "" {
			if out.PushedAt, err = time.Parse(time.RFC3339Nano, row.PushedAt); err != nil {
				return fmt.Errorf("alloc: workspace %s's last push is not a time", ws)
			}
		}
		found = true

		return nil
	})

	return out, found, err
}

// RecordPushObservation keeps what the notifier observed of a workspace's agent now, under the controller's
// fence, before anything it decided is sent, and says whether it was kept: only while the workspace still runs
// on the compute it was read on.
func (a *Allocator) RecordPushObservation(ctx context.Context, o PushObservation) (bool, error) {
	pushed := ""
	if !o.PushedAt.IsZero() {
		pushed = ts(o.PushedAt)
	}

	var n int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		if o.Pushing {
			pushed = ts(a.now())
		}

		var err error
		if n, err = state.WriteQueries(tx).RecordPushNotified(ctx, ledgerdb.RecordPushNotifiedParams{
			WorkspaceID: o.WorkspaceID, ComputeID: o.ComputeID, Run: o.Run, Observed: o.Observed, Pending: o.Pending,
			PushedAt: pushed,
		}); err != nil {
			return fmt.Errorf("alloc: record what the notifier observed: %w", err)
		}

		return nil
	})

	return n == 1, err
}

// dropEndedSessionsPush removes the web push devices of every session that has ended, in the write that ended
// them (#519, ADR-063): nothing is sent to, listed for or counted against a person for a device of a session
// over, whatever a pass is doing.
func dropEndedSessionsPush(ctx context.Context, q state.WriteOps) error {
	if _, err := q.DeletePushSubscriptionsOfEndedSessions(ctx); err != nil {
		return fmt.Errorf("alloc: drop ended sessions' web push devices: %w", err)
	}

	return nil
}
