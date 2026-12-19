package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// A browser session records the hostnames its requests named (#1587, migration 154): an
// application's operator opens a window, each session recorded while it is open makes a record
// in the transaction that records it, the controller asks the session's browser once before its
// release and settles the record, and the record is forgotten seven days after its session ends.
// What the browser said is the guest's word and decides nothing.

// RecordHostsWireVersion is the oldest wire whose node records a session's hosts
// (nodeapi.VersionBrowserRecordHosts, #1587, mirrored and held equal by the version test). A
// recording session placed on an older node is not held off it: its record is settled at once,
// unrecorded, HostsNodeTooOld.
const RecordHostsWireVersion = 121

// MaxHostRecording is the longest window an operator may open at once.
const MaxHostRecording = 24 * time.Hour

// SessionHostsKept is how long a session's record is kept once its session has ended.
const SessionHostsKept = 7 * 24 * time.Hour

// MaxSessionHosts is the most hosts a record keeps (nodeapi.MaxBrowserHosts).
const MaxSessionHosts = 256

// The states a session's record moves through, once each.
const (
	HostsToRead    = ""
	HostsAsked     = "asked"
	HostsRecorded  = "recorded"
	HostsNotRecord = "unrecorded"
)

// Why a recording session's record holds no hosts, a closed set: its node's or its engine's age,
// what its engine said, a read that could not be made, or a session whose browser never ran.
const (
	HostsNodeTooOld   = "node_too_old"
	HostsEngineTooOld = "engine_too_old"
	HostsNotRecording = "not_recording"
	HostsUnread       = "unread"
	HostsNeverStarted = "never_started"
)

// ErrHostRecording is a window an operator may not open: past MaxHostRecording, or already over.
var ErrHostRecording = errors.New("alloc: a host recording window is from now to at most 24 hours ahead")

// HostRecording is an application's window: sessions recorded before Until record their hosts.
type HostRecording struct {
	Until time.Time
	By    string
	At    time.Time
}

// SessionHost is one host a session's requests named, as its browser said.
type SessionHost struct {
	Host     string
	Requests int
	Answered bool
}

// SessionHostRecord is a recording session's record.
type SessionHostRecord struct {
	SessionID     string
	ApplicationID string
	State         string
	Reason        string
	NotHostnames  int
	Dropped       int
	CreatedAt     time.Time
	ReadAt        time.Time
	Hosts         []SessionHost
}

// SessionHostsRead is what a session's browser answered, for SettleSessionHosts: its hosts, the
// requests that named no hostname and the hosts past its bound, or why it recorded none.
type SessionHostsRead struct {
	Hosts        []SessionHost
	NotHostnames int
	Dropped      int
	Unrecorded   string
}

// SetHostRecording opens or moves an application's window to until, which is after now and at
// most MaxHostRecording ahead, recorded in the application's audit in the same transaction. A
// standing application only.
func (a *Allocator) SetHostRecording(ctx context.Context, id string, until time.Time, by string) error {
	now := a.now()

	switch {
	case !edgeSessionID.MatchString(id):
		return ErrApplicationNotFound
	case checkActor(by) != nil:
		return checkActor(by)
	case !until.After(now) || until.After(now.Add(MaxHostRecording)):
		return ErrHostRecording
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		if err := standingTx(ctx, q, id); err != nil {
			return err
		}

		if err := q.SetApplicationHostRecording(ctx, ledgerdb.SetApplicationHostRecordingParams{
			ApplicationID: id, Until: ts(until), SetBy: by, SetAt: ts(now),
		}); err != nil {
			return fmt.Errorf("alloc: set application %s's host recording: %w", id, err)
		}

		return a.recordApplicationEventTx(ctx, q, id, application.EventRecordHosts, "", by, "until "+ts(until))
	})
}

// ClearHostRecording closes an application's window, answering whether one was open; sessions
// already recording go on recording. A window closed is recorded in the audit; none is not.
func (a *Allocator) ClearHostRecording(ctx context.Context, id, by string) (bool, error) {
	switch {
	case !edgeSessionID.MatchString(id):
		return false, ErrApplicationNotFound
	case checkActor(by) != nil:
		return false, checkActor(by)
	}

	var cleared bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		if _, err := q.ReadApplication(ctx, id); errors.Is(err, sql.ErrNoRows) {
			return ErrApplicationNotFound
		} else if err != nil {
			return fmt.Errorf("alloc: read application %s: %w", id, err)
		}

		n, err := q.ClearApplicationHostRecording(ctx, id)
		if err != nil {
			return fmt.Errorf("alloc: clear application %s's host recording: %w", id, err)
		}

		if cleared = n > 0; !cleared {
			return nil
		}

		return a.recordApplicationEventTx(ctx, q, id, application.EventRecordHosts, "", by, "off")
	})

	return cleared, err
}

// HostRecordingOf is an application's window, false with none.
func (a *Allocator) HostRecordingOf(ctx context.Context, id string) (HostRecording, bool, error) {
	var rows []ledgerdb.ApplicationHostRecording

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		var err error

		rows, err = q.ReadApplicationHostRecording(ctx, id)

		return err
	})

	switch {
	case err != nil:
		return HostRecording{}, false, fmt.Errorf("alloc: read application %s's host recording: %w", id, err)
	case len(rows) == 0:
		return HostRecording{}, false, nil
	}

	return HostRecording{Until: parseStamp(rows[0].Until), By: rows[0].SetBy, At: parseStamp(rows[0].SetAt)}, true, nil
}

// recordsHostsTx makes a session's record where its application's window is open at now (#1587),
// in the transaction that records the session: settled at once, unrecorded, where its node is
// below RecordHostsWireVersion. It answers whether the session records.
func recordsHostsTx(ctx context.Context, q state.WriteOps, sessionID, appID string, now time.Time, wire int,
) (bool, error) {
	rows, err := q.ReadApplicationHostRecording(ctx, appID)
	if err != nil {
		return false, fmt.Errorf("alloc: read application %s's host recording: %w", appID, err)
	}

	if len(rows) == 0 || !parseStamp(rows[0].Until).After(now) {
		return false, nil
	}

	at := ts(now)

	if err := q.InsertBrowserSessionHostRecord(ctx, ledgerdb.InsertBrowserSessionHostRecordParams{
		SessionID: sessionID, ApplicationID: appID, CreatedAt: at,
	}); err != nil {
		return false, fmt.Errorf("alloc: record session %s's host record: %w", sessionID, err)
	}

	if wire < RecordHostsWireVersion {
		if _, err := q.SettleBrowserSessionHostRecord(ctx, ledgerdb.SettleBrowserSessionHostRecordParams{
			State: HostsNotRecord, Reason: HostsNodeTooOld, At: at, SessionID: sessionID,
		}); err != nil {
			return false, fmt.Errorf("alloc: settle session %s's host record: %w", sessionID, err)
		}
	}

	return true, nil
}

// SessionHostRecordOf is a session's record without its hosts, false for a session that does not
// record.
func (a *Allocator) SessionHostRecordOf(ctx context.Context, sessionID string) (SessionHostRecord, bool, error) {
	var rows []ledgerdb.BrowserSessionHostRecord

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		var err error

		rows, err = q.ReadBrowserSessionHostRecord(ctx, sessionID)

		return err
	})

	switch {
	case err != nil:
		return SessionHostRecord{}, false, fmt.Errorf("alloc: read session %s's host record: %w", sessionID, err)
	case len(rows) == 0:
		return SessionHostRecord{}, false, nil
	}

	return hostRecordFrom(rows[0]), true, nil
}

// SessionHostRecordWithHosts is a session's record with its hosts, false for a session that does
// not record.
func (a *Allocator) SessionHostRecordWithHosts(ctx context.Context, sessionID string,
) (SessionHostRecord, bool, error) {
	var (
		rec SessionHostRecord
		ok  bool
	)

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		rows, err := q.ReadBrowserSessionHostRecord(ctx, sessionID)
		if err != nil || len(rows) == 0 {
			return err
		}

		rec, ok = hostRecordFrom(rows[0]), true

		hosts, err := q.ListBrowserSessionHosts(ctx, sessionID)
		if err != nil {
			return err
		}

		for _, h := range hosts {
			rec.Hosts = append(rec.Hosts, SessionHost{Host: h.Host, Requests: int(h.Requests), Answered: h.Answered == 1})
		}

		return nil
	})
	if err != nil {
		return SessionHostRecord{}, false, fmt.Errorf("alloc: read session %s's host record: %w", sessionID, err)
	}

	return rec, ok, nil
}

// RecordingSessionsOf are the sessions of an application that record their hosts, as a set.
func (a *Allocator) RecordingSessionsOf(ctx context.Context, appID string) (map[string]bool, error) {
	var ids []string

	err := a.db.View(ctx, func(tx querier) error {
		var err error

		ids, err = state.ReadQueries(tx).ListRecordingSessionsOf(ctx, appID)

		return err
	})
	if err != nil {
		return nil, fmt.Errorf("alloc: read application %s's recording sessions: %w", appID, err)
	}

	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}

	return out, nil
}

// AskSessionHosts marks a session's record asked before its browser is asked (#1587), answering
// whether this call may ask it: false where it was asked or settled already, so a controller
// started again never asks a browser twice.
func (a *Allocator) AskSessionHosts(ctx context.Context, sessionID string) (bool, error) {
	var marked bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		n, err := state.WriteQueries(tx).MarkBrowserSessionHostsAsked(ctx, ledgerdb.MarkBrowserSessionHostsAskedParams{
			At: ts(a.now()), SessionID: sessionID,
		})
		if err != nil {
			return fmt.Errorf("alloc: mark session %s's hosts asked: %w", sessionID, err)
		}

		marked = n > 0

		return nil
	})

	return marked, err
}

// UnaskSessionHosts gives back a session's read its node was proved never handed (#2316): a
// record asked goes back to be read, so the read is owed, not spent; one settled is kept.
func (a *Allocator) UnaskSessionHosts(ctx context.Context, sessionID string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).UnmarkBrowserSessionHostsAsked(ctx, sessionID); err != nil {
			return fmt.Errorf("alloc: give back session %s's host read: %w", sessionID, err)
		}

		return nil
	})
}

// SettleSessionHosts settles a session's record with what its browser answered, once: a record
// settled already keeps its first settlement. Each host is kept only where
// application.ParseAllowedHost admits it as it was given, at most MaxSessionHosts of them; the
// requests of one it refuses are counted as naming no hostname, and a host past the bound as
// dropped. An answer naming a reason outside the closed set is settled unread.
func (a *Allocator) SettleSessionHosts(ctx context.Context, sessionID string, read SessionHostsRead) error {
	settled, reason := HostsRecorded, ""

	var kept []SessionHost

	notHostnames, dropped := max(read.NotHostnames, 0), max(read.Dropped, 0)

	switch read.Unrecorded {
	case "":
		seen := make(map[string]bool, len(read.Hosts))

		for _, h := range read.Hosts {
			name, err := application.ParseAllowedHost(h.Host)

			switch {
			case err != nil || name != h.Host || h.Requests < 1:
				notHostnames += max(h.Requests, 0)
			case seen[name]:
			case len(kept) == MaxSessionHosts:
				dropped++
			default:
				seen[name] = true
				kept = append(kept, h)
			}
		}
	case HostsEngineTooOld, HostsNotRecording, HostsNodeTooOld, HostsUnread, HostsNeverStarted:
		settled, reason, notHostnames, dropped = HostsNotRecord, read.Unrecorded, 0, 0
	default:
		settled, reason, notHostnames, dropped = HostsNotRecord, HostsUnread, 0, 0
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		n, err := q.SettleBrowserSessionHostRecord(ctx, ledgerdb.SettleBrowserSessionHostRecordParams{
			State: settled, Reason: reason, NotHostnames: int64(notHostnames), Dropped: int64(dropped),
			At: ts(a.now()), SessionID: sessionID,
		})
		if err != nil {
			return fmt.Errorf("alloc: settle session %s's host record: %w", sessionID, err)
		}

		// SETTLED ONCE: a record already settled, or none, keeps what it holds.
		if n == 0 {
			return nil
		}

		for _, h := range kept {
			if err := q.InsertBrowserSessionHost(ctx, ledgerdb.InsertBrowserSessionHostParams{
				SessionID: sessionID, Host: h.Host, Requests: int64(h.Requests), Answered: boolInt(h.Answered),
			}); err != nil {
				return fmt.Errorf("alloc: record session %s's host: %w", sessionID, err)
			}
		}

		return nil
	})
}

// SessionHostRecordsOf are an application's recording sessions' records with their hosts, newest
// first, at most limit.
func (a *Allocator) SessionHostRecordsOf(ctx context.Context, appID string, limit int,
) ([]SessionHostRecord, error) {
	var out []SessionHostRecord

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		rows, err := q.ListBrowserSessionHostRecordsOf(ctx, ledgerdb.ListBrowserSessionHostRecordsOfParams{
			ApplicationID: appID, RowLimit: int64(max(limit, 1)),
		})
		if err != nil {
			return err
		}

		for _, r := range rows {
			rec := hostRecordFrom(r)

			hosts, err := q.ListBrowserSessionHosts(ctx, r.SessionID)
			if err != nil {
				return err
			}

			for _, h := range hosts {
				rec.Hosts = append(rec.Hosts, SessionHost{Host: h.Host, Requests: int(h.Requests),
					Answered: h.Answered == 1})
			}

			out = append(out, rec)
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("alloc: read application %s's host records: %w", appID, err)
	}

	return out, nil
}

// ForgetSessionHostsBefore forgets the records, and their hosts, of sessions that ended before
// before, a batch at a time, never one younger than SessionHostsKept.
func (a *Allocator) ForgetSessionHostsBefore(ctx context.Context, before time.Time) (int64, error) {
	if before.After(a.now().Add(-SessionHostsKept)) {
		return 0, fmt.Errorf("alloc: a session's hosts are kept %s after it ends; refusing to forget what is "+
			"younger", SessionHostsKept)
	}

	var forgot int64

	for _, forget := range []func(state.WriteOps) (int64, error){
		func(q state.WriteOps) (int64, error) {
			return q.ForgetBrowserSessionHostsBefore(ctx, ledgerdb.ForgetBrowserSessionHostsBeforeParams{
				Before: ts(before), MaxRows: auditForgetBatch})
		},
		func(q state.WriteOps) (int64, error) {
			return q.ForgetBrowserSessionHostRecordsBefore(ctx, ledgerdb.ForgetBrowserSessionHostRecordsBeforeParams{
				Before: ts(before), MaxRows: auditForgetBatch})
		},
	} {
		for ctx.Err() == nil {
			var n int64

			if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
				var err error

				n, err = forget(state.WriteQueries(tx))

				return err
			}); err != nil {
				return forgot, fmt.Errorf("alloc: forget sessions' hosts before %s: %w", ts(before), err)
			}

			forgot += n

			if n == 0 {
				break
			}
		}
	}

	return forgot, ctx.Err()
}

func hostRecordFrom(r ledgerdb.BrowserSessionHostRecord) SessionHostRecord {
	rec := SessionHostRecord{SessionID: r.SessionID, ApplicationID: r.ApplicationID, State: r.State,
		Reason: r.Reason, NotHostnames: int(r.NotHostnames), Dropped: int(r.Dropped),
		CreatedAt: parseStamp(r.CreatedAt)}
	if r.ReadAt != "" {
		rec.ReadAt = parseStamp(r.ReadAt)
	}

	return rec
}

// standingTx refuses an application that does not exist or was removed.
func standingTx(ctx context.Context, q state.WriteOps, id string) error {
	r, err := q.ReadApplication(ctx, id)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrApplicationNotFound
	case err != nil:
		return fmt.Errorf("alloc: read application %s: %w", id, err)
	case r.RemovedAt != "":
		return fmt.Errorf("%w: %s", ErrApplicationRemoved, id)
	}

	return nil
}
