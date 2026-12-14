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

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// A BROWSER SESSION'S EGRESS ADDRESS, MEASURED (#1565). As a session starts, its node dials the
// edge's probe from the session's own network namespace before its guest exists, presenting
// the session's probe, and the edge records the source address it saw: a session's address is
// billet's measurement of that run, never a node's or a guest's word. Migration 155.

// ErrEgressProbeUnknown is a probe the ledger records nothing for: none like it was made, its
// session's address is recorded already, or it was made more than EgressProbeWithin ago.
var ErrEgressProbeUnknown = errors.New("alloc: no session waits for this egress probe")

// ErrEgressNotPublic is an address the edge saw that is not one a session leaves from: a
// proxy's, a tunnel's or this network's own, which says nothing of where a session goes.
var ErrEgressNotPublic = errors.New("alloc: the address seen is not a public one a session leaves from")

// EgressProbeWithin is how long after its making a session's probe records an address: a
// session's start, its restore and its fork's proof among it, is far shorter.
const EgressProbeWithin = time.Hour

// egressProbe is a probe's one form: 32 random bytes, unpadded base64url.
var egressProbe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// sharedAddressSpace is RFC 6598's carrier-grade NAT range, which netip counts neither private
// nor anything else.
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// SessionEgress is what was measured of a session's egress: Address is zero while unknown (no
// probe was asked of its node, or none arrived).
type SessionEgress struct {
	Address    netip.Addr
	MeasuredAt time.Time
}

// SessionEgressProbe is session's probe, made once: a start asked again sends the one made
// first, so a node asked twice presents the same probe.
func (a *Allocator) SessionEgressProbe(ctx context.Context, session string) (string, error) {
	if !edgeSessionID.MatchString(session) {
		return "", fmt.Errorf("%w: %q", ErrBrowserSessionNotFound, session)
	}

	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("alloc: make a session's egress probe: %w", err)
	}

	made := base64.RawURLEncoding.EncodeToString(raw[:])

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
// EgressProbeWithin of the probe's making: ErrEgressNotPublic for an address no session leaves
// from, ErrEgressProbeUnknown for a probe that records nothing.
func (a *Allocator) RecordSessionEgress(ctx context.Context, probe string, seen netip.Addr) error {
	seen = seen.Unmap().WithZone("")

	switch {
	case !egressProbe.MatchString(probe):
		return ErrEgressProbeUnknown
	case !PublicEgress(seen):
		return ErrEgressNotPublic
	}

	now := a.now()

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		n, err := state.WriteQueries(tx).RecordBrowserSessionEgress(ctx, ledgerdb.RecordBrowserSessionEgressParams{
			Address: seen.String(), At: ts(now), Probe: probe, MadeAfter: ts(now.Add(-EgressProbeWithin)),
		})

		switch {
		case err != nil:
			return fmt.Errorf("alloc: record a session's egress address: %w", err)
		case n == 0:
			return ErrEgressProbeUnknown
		}

		return nil
	})
}

// PublicEgress says addr is one a session can leave from: a global unicast address that is
// neither private, loopback, link-local nor carrier-grade NAT's.
func PublicEgress(addr netip.Addr) bool {
	return addr.IsValid() && addr.IsGlobalUnicast() && !addr.IsPrivate() && !addr.IsLoopback() &&
		!addr.IsLinkLocalUnicast() && !sharedAddressSpace.Contains(addr)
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

		addr, err := netip.ParseAddr(rows[0].Address)
		if err != nil {
			return fmt.Errorf("alloc: session %s's egress address %q does not read: %w", session, rows[0].Address, err)
		}

		out = SessionEgress{Address: addr, MeasuredAt: parseStamp(rows[0].MeasuredAt)}

		return nil
	})

	return out, err
}
