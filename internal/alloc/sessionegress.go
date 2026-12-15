package alloc

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"time"

	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// A BROWSER SESSION'S EGRESS ADDRESS, MEASURED (#1565). As a session starts, its node dials the
// edge's probe from the session's own network namespace before its guest exists, presenting
// the session's probe, and the edge records the source address it saw: a session's address is
// billet's measurement of that run, never a node's or a guest's word. Migration 157.

// ErrEgressProbeUnknown is a probe the ledger records nothing for: none like it was made, its
// session's address is recorded already, or it was made more than EgressProbeWithin ago.
var ErrEgressProbeUnknown = errors.New("alloc: no session waits for this egress probe")

// ErrEgressMismatch is a strict context's session (#1565) seen from an address that is not its
// context's pin: its address is recorded, and its start refused by its node.
var ErrEgressMismatch = errors.New("alloc: the strict context's session was seen from an address that is not its pin")

// ErrEgressAddress is an address the edge saw that is no IPv4 address, which no session leaves
// from. Whether it is a public one is the edge's caller's to judge (workspacenet.IsPublic, the one
// judge), before it asks the ledger.
var ErrEgressAddress = errors.New("alloc: the address seen is no IPv4 address a session leaves from")

// EgressProbeWithin is how long after its making a session's probe records an address: a
// session's start, its restore and its fork's proof among it, is far shorter.
const EgressProbeWithin = time.Hour

// egressProbe is a probe's one form: 32 random bytes, unpadded base64url.
var egressProbe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// SessionEgress is what was measured of a session's egress: Address is zero while unknown (no
// probe was asked of its node, or none arrived).
type SessionEgress struct {
	Address    netip.Addr
	MeasuredAt time.Time
}

// SessionEgressProbe is session's probe, made once: a start asked again sends the one made
// first, so a node asked twice presents the same probe, read without the writer once made.
func (a *Allocator) SessionEgressProbe(ctx context.Context, session string) (string, error) {
	if !edgeSessionID.MatchString(session) {
		return "", fmt.Errorf("%w: %q", ErrBrowserSessionNotFound, session)
	}

	var made string

	if err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ReadBrowserSessionEgress(ctx, session)
		if err == nil && len(rows) == 1 {
			made = rows[0].Probe
		}

		return err
	}); err != nil {
		return "", fmt.Errorf("alloc: read session %s's egress probe: %w", session, err)
	}

	if made != "" {
		return made, nil
	}

	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("alloc: make a session's egress probe: %w", err)
	}

	return a.makeEgressProbe(ctx, session, base64.RawURLEncoding.EncodeToString(raw[:]))
}

// makeEgressProbe makes made session's probe, unless one was made meanwhile (another controller's
// start, between the read and this write), which it answers instead.
func (a *Allocator) makeEgressProbe(ctx context.Context, session, made string) (string, error) {
	var probe string

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		if _, err := q.InsertBrowserSessionEgressProbe(ctx, ledgerdb.InsertBrowserSessionEgressProbeParams{
			SessionID: session, Probe: made, CreatedAt: ts(a.now()),
		}); err != nil {
			return fmt.Errorf("alloc: make session %s's egress probe: %w", session, err)
		}

		rows, err := q.ReadBrowserSessionEgress(ctx, session)
		if err != nil {
			return fmt.Errorf("alloc: read session %s's egress probe: %w", session, err)
		}

		if len(rows) != 1 {
			return fmt.Errorf("alloc: session %s's egress probe reads %d rows", session, len(rows))
		}

		probe = rows[0].Probe

		return nil
	})

	return probe, err
}

// RecordSessionEgress records seen as the address of the session holding probe, once and within
// EgressProbeWithin of the probe's making: ErrEgressAddress for an address that is no IPv4 one,
// ErrEgressProbeUnknown for a probe that records nothing. A probe no session awaits is answered
// from a read, never taking the writer.
func (a *Allocator) RecordSessionEgress(ctx context.Context, probe string, seen netip.Addr) error {
	seen = seen.Unmap().WithZone("")

	switch {
	case !egressProbe.MatchString(probe):
		return ErrEgressProbeUnknown
	case !seen.Is4():
		return ErrEgressAddress
	}

	now := a.now()
	madeAfter := ts(now.Add(-EgressProbeWithin))

	var awaited bool

	if err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).AwaitingBrowserSessionEgress(ctx, ledgerdb.AwaitingBrowserSessionEgressParams{
			Probe: probe, MadeAfter: madeAfter,
		})
		awaited = len(rows) == 1

		return err
	}); err != nil {
		return fmt.Errorf("alloc: read a session's egress probe: %w", err)
	}

	if !awaited {
		return a.recordedAgain(ctx, probe, seen, madeAfter)
	}

	var mismatch bool

	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		n, err := state.WriteQueries(tx).RecordBrowserSessionEgress(ctx, ledgerdb.RecordBrowserSessionEgressParams{
			Address: seen.String(), At: ts(now), Probe: probe, MadeAfter: madeAfter,
		})

		switch {
		case err != nil:
			return fmt.Errorf("alloc: record a session's egress address: %w", err)
		case n == 0:
			return ErrEgressProbeUnknown
		}

		// AND ITS HOST'S, its most recent measurement (#1565), where a context's next session prefers
		// to be placed.
		if err := state.WriteQueries(tx).RecordNodeEgress(ctx, ledgerdb.RecordNodeEgressParams{
			Address: seen.String(), At: ts(now), Probe: probe,
		}); err != nil {
			return fmt.Errorf("alloc: record a host's egress address: %w", err)
		}

		// A STRICT CONTEXT'S SESSION IS HELD TO ITS PIN (#1565), its first one pinning it, in this
		// transaction and only where it is still empty: two first sessions pin one.
		mismatch, err = a.strictMismatchTx(ctx, state.WriteQueries(tx), probe, madeAfter, seen.String(), ts(now))

		return err
	}); err != nil {
		return err
	}

	if mismatch {
		return ErrEgressMismatch
	}

	return nil
}

// BrowserSessionEgress is what was measured of session's egress: zero while unknown.
func (a *Allocator) BrowserSessionEgress(ctx context.Context, session string) (SessionEgress, error) {
	var out SessionEgress

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ReadBrowserSessionEgress(ctx, session)
		if err != nil {
			return fmt.Errorf("alloc: read session %s's egress: %w", session, err)
		}

		if len(rows) != 1 || rows[0].Address == "" {
			return nil
		}

		// AN ADDRESS BILLET DID NOT WRITE is unknown, as a context's runs say it, and fails no
		// session's read.
		state, address, at := egressRead(rows[0].Address, rows[0].MeasuredAt)
		if state != browser.EgressMeasured {
			return nil
		}

		out = SessionEgress{Address: netip.MustParseAddr(address), MeasuredAt: at}

		return nil
	})

	return out, err
}

// recordedAgain answers a probe presented again whose address is recorded already: a strict context's
// start asked again (#1565), matching when it was seen from the address recorded and that is its
// context's pin, a mismatch when its context's pin is another; anything else, as before, a probe that
// records nothing.
func (a *Allocator) recordedAgain(ctx context.Context, probe string, seen netip.Addr, madeAfter string) error {
	var answer error = ErrEgressProbeUnknown

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		rows, err := q.ReadBrowserSessionEgressByProbe(ctx, ledgerdb.ReadBrowserSessionEgressByProbeParams{
			Probe: probe, MadeAfter: madeAfter,
		})
		if err != nil || len(rows) != 1 || rows[0].Address == "" {
			return err
		}

		pin, strict, err := strictPinOfSessionTx(ctx, q, rows[0].SessionID)

		switch {
		case err != nil:
			return err
		case !strict || pin == "":
		case pin == rows[0].Address && seen.String() == pin:
			answer = nil
		default:
			answer = ErrEgressMismatch
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("alloc: read a session's egress probe: %w", err)
	}

	return answer
}

// strictPinOfSessionTx is session's context's pin, and whether the session is held to it: placed
// strict, and its context strict still.
func strictPinOfSessionTx(ctx context.Context, q state.ReadOps, session string) (string, bool, error) {
	s, err := q.ReadBrowserSession(ctx, session)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}

	if err != nil {
		return "", false, fmt.Errorf("alloc: read session %s: %w", session, err)
	}

	if s.StrictEgress != 1 || s.ContextID == "" {
		return "", false, nil
	}

	c, err := q.ReadBrowserContext(ctx, s.ContextID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("alloc: read browser context %s: %w", s.ContextID, err)
	case c.StrictEgress != 1:
		return "", false, nil
	}

	return c.EgressPin, true, nil
}

// strictMismatchTx holds the session whose probe it is to its strict context's pin, the address just
// recorded at at: the first one pins it, where it is still empty; true for one seen elsewhere.
func (a *Allocator) strictMismatchTx(ctx context.Context, q state.WriteOps, probe, madeAfter, address, at string,
) (bool, error) {
	rows, err := q.ReadBrowserSessionEgressByProbe(ctx, ledgerdb.ReadBrowserSessionEgressByProbeParams{
		Probe: probe, MadeAfter: madeAfter,
	})
	if err != nil || len(rows) != 1 {
		return false, err
	}

	s, err := q.ReadBrowserSession(ctx, rows[0].SessionID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("alloc: read session %s: %w", rows[0].SessionID, err)
	case s.StrictEgress != 1 || s.ContextID == "":
		return false, nil
	}

	// THE PIN IS WRITTEN FIRST, only where its context is strict and holds none, and read after: the
	// write is the decision, so a second first session finds the pin the first one wrote.
	pinned, err := q.PinBrowserContextEgress(ctx, ledgerdb.PinBrowserContextEgressParams{
		ID: s.ContextID, EgressPin: address, EgressPinnedAt: at,
	})
	if err != nil {
		return false, fmt.Errorf("alloc: pin browser context %s: %w", s.ContextID, err)
	}

	pin, strict, err := strictPinOfSessionTx(ctx, q, s.ID)
	if err != nil || !strict {
		return false, err
	}

	if pinned == 1 {
		if err := a.auditTx(ctx, q, audit{applicationID: s.ApplicationID,
			kind:    application.EventContextEgressChanged,
			subject: application.Subject(application.SubjectContext, s.ContextID), actor: application.ActorController,
			detail: "strict true pin none -> strict true pin " + address}); err != nil {
			return false, err
		}
	}

	return pin != address, nil
}
