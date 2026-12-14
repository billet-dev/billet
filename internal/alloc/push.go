package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
// before; a device past the person's MaxPushSubscriptions is refused, ErrTooManyPushSubscriptions. It
// answers the row's id, the earlier one's where it replaced one.
func (a *Allocator) RecordPushSubscription(ctx context.Context, s PushSubscription) (string, error) {
	if s.ID == "" || s.OwnerID <= 0 || s.SessionID == "" || s.EndpointHash == "" || s.Service == "" ||
		s.DataKeyID == "" || s.Sealed == "" {
		return "", errors.New("alloc: a push subscription names its id, its owner, its session, its endpoint's " +
			"hash, its service, its data key and its sealed value")
	}

	id := s.ID

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		read := state.ReadQueries(tx)

		earlier, err := read.ReadPushSubscriptionByEndpoint(ctx, ledgerdb.ReadPushSubscriptionByEndpointParams{
			OwnerID: s.OwnerID, EndpointHash: s.EndpointHash})
		switch {
		case err == nil:
			// THE SAME DEVICE SUBSCRIBING AGAIN keeps its row's id and replaces its keys.
			id = earlier
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: read a person's subscription: %w", err)
		default:
			held, err := read.CountPushSubscriptions(ctx, s.OwnerID)
			if err != nil {
				return fmt.Errorf("alloc: count a person's subscriptions: %w", err)
			}
			if held >= MaxPushSubscriptions {
				return ErrTooManyPushSubscriptions
			}
		}

		if err := state.WriteQueries(tx).RecordPushSubscription(ctx, ledgerdb.RecordPushSubscriptionParams{
			SubscriptionID: id, OwnerID: s.OwnerID, SessionID: s.SessionID, EndpointHash: s.EndpointHash,
			Service: s.Service, DataKeyID: s.DataKeyID, Sealed: s.Sealed, CreatedAt: ts(a.now()),
		}); err != nil {
			return fmt.Errorf("alloc: record a push subscription: %w", err)
		}

		return nil
	})

	return id, err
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

// SealedPushSubscription is one subscription to send to, sealed under the data key it names.
type SealedPushSubscription struct {
	ID        string
	DataKeyID string
	Sealed    string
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
			out = append(out, SealedPushSubscription{ID: r.SubscriptionID, DataKeyID: r.DataKeyID, Sealed: r.Sealed})
		}

		return nil
	})

	return out, err
}

// DeletePushSubscription removes one of a person's devices, and says whether it was theirs to remove.
func (a *Allocator) DeletePushSubscription(ctx context.Context, ownerID int64, id string) (bool, error) {
	var n int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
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

// ForgetPushSubscription removes a subscription its push service said is gone.
func (a *Allocator) ForgetPushSubscription(ctx context.Context, id string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).ForgetPushSubscription(ctx, id); err != nil {
			return fmt.Errorf("alloc: forget a push subscription: %w", err)
		}

		return nil
	})
}

// DropPushSubscriptionsOfSession removes the subscriptions one session made, at its sign-out or revocation.
func (a *Allocator) DropPushSubscriptionsOfSession(ctx context.Context, sessionID string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).DeletePushSubscriptionsOfSession(ctx, sessionID); err != nil {
			return fmt.Errorf("alloc: drop a session's push subscriptions: %w", err)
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
		if observed, err = w.DeleteStalePushNotified(ctx); err != nil {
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

// PushWorkspaces are up to limit running workspaces whose owner holds a subscription whose session stands
// at now.
func (a *Allocator) PushWorkspaces(ctx context.Context, now time.Time, limit int) ([]PushWorkspace, error) {
	var out []PushWorkspace

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListPushWorkspaces(ctx, ledgerdb.ListPushWorkspacesParams{Now: ts(now),
			MaxRows: int64(limit)})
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

// PushObservation is what the notifier last observed of a workspace's agent, on which compute, the event
// owed once a minute has passed since its last push, and when it last pushed (zero for never).
type PushObservation struct {
	WorkspaceID string
	ComputeID   string
	Observed    string
	Pending     string
	PushedAt    time.Time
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
		out = PushObservation{WorkspaceID: row.WorkspaceID, ComputeID: row.ComputeID, Observed: row.Observed,
			Pending: row.Pending}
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
// fence, before anything it decided is sent.
func (a *Allocator) RecordPushObservation(ctx context.Context, o PushObservation) error {
	pushed := ""
	if !o.PushedAt.IsZero() {
		pushed = ts(o.PushedAt)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := state.WriteQueries(tx).RecordPushNotified(ctx, ledgerdb.RecordPushNotifiedParams{
			WorkspaceID: o.WorkspaceID, ComputeID: o.ComputeID, Observed: o.Observed, Pending: o.Pending,
			PushedAt: pushed,
		}); err != nil {
			return fmt.Errorf("alloc: record what the notifier observed: %w", err)
		}

		return nil
	})
}
