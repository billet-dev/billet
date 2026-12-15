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
		return ErrEgressProbeUnknown
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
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

		return nil
	})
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
