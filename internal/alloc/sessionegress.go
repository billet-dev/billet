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
// from a read, taking the writer only to pin a strict context its application cleared, from the
// address its session was recorded at and is seen at again.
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

	var held pinHold

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		n, err := state.WriteQueries(tx).RecordBrowserSessionEgress(ctx, ledgerdb.RecordBrowserSessionEgressParams{
			Address: seen.String(), At: ts(now), Probe: probe, MadeAfter: madeAfter,
		})

		switch {
		case err != nil:
			return fmt.Errorf("alloc: record a session's egress address: %w", err)
		case n == 0:
			return errRecordedMeanwhile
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
		held, err = a.holdToPinTx(ctx, state.WriteQueries(tx), probe, madeAfter, seen, ts(now))

		return err
	})

	// PRESENTED TWICE AT ONCE: the other presentation recorded it, and this one is answered as one
	// presented again.
	if errors.Is(err, errRecordedMeanwhile) {
		return a.recordedAgain(ctx, probe, seen, madeAfter)
	}

	if err != nil {
		return err
	}

	if held == pinMismatched {
		return ErrEgressMismatch
	}

	return nil
}

// errRecordedMeanwhile is a probe whose address another presentation recorded between the read and
// the write.
var errRecordedMeanwhile = errors.New("alloc: the probe's address was recorded meanwhile")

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
// start asked again (#1565), held to its context's pin as its first presentation was, its recorded
// address pinning a context its application cleared meanwhile, and nothing to match once its context
// is loose; any other, as before, a probe that records nothing. In a write, since it may pin.
func (a *Allocator) recordedAgain(ctx context.Context, probe string, seen netip.Addr, madeAfter string) error {
	// FROM A READ FIRST: the route is anonymous, so a probe nobody made, a loose one, and every one
	// whose answer needs no pin written never take the writer.
	var (
		held  pinHold
		write bool
	)

	err := a.db.View(ctx, func(q querier) error {
		var err error

		held, write, err = judgeAgain(ctx, state.ReadQueries(q), probe, madeAfter, seen)

		return err
	})

	switch {
	case errors.Is(err, errNotRecorded):
		return ErrEgressProbeUnknown
	case err != nil:
		return fmt.Errorf("alloc: judge a session's egress probe again: %w", err)
	case !write:
		return heldAnswer(held)
	}

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		var err error

		held, err = a.holdToPinTx(ctx, state.WriteQueries(tx), probe, madeAfter, seen, ts(a.now()))

		return err
	})

	switch {
	case errors.Is(err, errNotRecorded):
		return ErrEgressProbeUnknown
	case err != nil:
		return fmt.Errorf("alloc: judge a session's egress probe again: %w", err)
	}

	return heldAnswer(held)
}

// heldAnswer is what a probe presented again answers for what holding it found: a loose session's
// probe records nothing, as it did before strict contexts.
func heldAnswer(held pinHold) error {
	switch held {
	case pinMatched:
		return nil
	case pinMismatched:
		return ErrEgressMismatch
	default:
		return ErrEgressProbeUnknown
	}
}

// judgeAgain judges a probe presented again from the ledger as read, as holdToPinTx would: write says
// only a write can answer it, a strict context its application cleared, its session seen again at the
// address it was recorded at, which pins it.
func judgeAgain(ctx context.Context, q state.ReadOps, probe, madeAfter string, seen netip.Addr,
) (pinHold, bool, error) {
	rows, err := q.ReadBrowserSessionEgressByProbe(ctx, ledgerdb.ReadBrowserSessionEgressByProbeParams{
		Probe: probe, MadeAfter: madeAfter,
	})

	switch {
	case err != nil:
		return pinNotHeld, false, fmt.Errorf("alloc: read a session's egress probe: %w", err)
	case len(rows) != 1 || rows[0].Address == "":
		return pinNotHeld, false, errNotRecorded
	}

	address := rows[0].Address

	s, err := q.ReadBrowserSession(ctx, rows[0].SessionID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return pinNotHeld, false, nil
	case err != nil:
		return pinNotHeld, false, fmt.Errorf("alloc: read session %s: %w", rows[0].SessionID, err)
	case s.StrictEgress != 1 || s.ContextID == "":
		return pinNotHeld, false, nil
	}

	c, err := q.ReadBrowserContext(ctx, s.ContextID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return pinMatched, false, nil
	case err != nil:
		return pinNotHeld, false, fmt.Errorf("alloc: read browser context %s: %w", s.ContextID, err)
	case c.StrictEgress != 1 || c.DeletedAt != "":
		return pinMatched, false, nil
	case seen.String() != address:
		return pinMismatched, false, nil
	case c.EgressPin == "" && !mayPin(&s):
		// ONLY A START ASKED AGAIN PINS, and anything else is refused as holdToPinTx refuses it.
		return pinMismatched, false, nil
	case c.EgressPin == "":
		return pinMatched, true, nil
	case c.EgressPin != address:
		return pinMismatched, false, nil
	}

	return pinMatched, false, nil
}

// pinHold is what holding a session to its strict context's pin found.
type pinHold int

const (
	// pinNotHeld is a session placed loose, held to nothing.
	pinNotHeld pinHold = iota
	// pinMatched is a strict session seen at its pin, or whose context is loose or gone now.
	pinMatched
	// pinMismatched is a strict session whose address recorded, or seen now, is not its pin.
	pinMismatched
)

// errNotRecorded is a probe of no session's, or whose address is not recorded.
var errNotRecorded = errors.New("alloc: the probe's address is not recorded")

// holdToPinTx holds the session whose probe it is, its address recorded, to its strict context's pin,
// seen from seen now: the session's recorded address pins its context where the pin is still empty,
// audited as the controller's, written first and read after, so the write is the decision and a second
// first session finds the pin the first one wrote; mismatched unless the address recorded and seen are
// both the pin. A session placed loose is held to nothing, and a strict one whose context is loose or
// gone now matches, having nothing to match. errNotRecorded for a probe whose address is not recorded.
func (a *Allocator) holdToPinTx(ctx context.Context, q state.WriteOps, probe, madeAfter string, seen netip.Addr,
	at string,
) (pinHold, error) {
	rows, err := q.ReadBrowserSessionEgressByProbe(ctx, ledgerdb.ReadBrowserSessionEgressByProbeParams{
		Probe: probe, MadeAfter: madeAfter,
	})

	switch {
	case err != nil:
		return pinNotHeld, fmt.Errorf("alloc: read a session's egress probe: %w", err)
	case len(rows) != 1 || rows[0].Address == "":
		return pinNotHeld, errNotRecorded
	}

	address := rows[0].Address

	s, err := q.ReadBrowserSession(ctx, rows[0].SessionID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		// ITS SESSION GONE: nothing is held to anything.
		return pinNotHeld, nil
	case err != nil:
		return pinNotHeld, fmt.Errorf("alloc: read session %s: %w", rows[0].SessionID, err)
	case s.StrictEgress != 1 || s.ContextID == "":
		return pinNotHeld, nil
	}

	// ONLY FROM THE ADDRESS SEEN NOW, AND BY A START: a session presented again from elsewhere, or one
	// no longer starting, pins nothing, never undoing its application's clearing, and is refused.
	if seen.String() == address && mayPin(&s) {
		if err := a.pinFirstTx(ctx, q, s.ApplicationID, s.ContextID, address, at); err != nil {
			return pinNotHeld, err
		}
	}

	c, err := q.ReadBrowserContext(ctx, s.ContextID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return pinMatched, nil
	case err != nil:
		return pinNotHeld, fmt.Errorf("alloc: read browser context %s: %w", s.ContextID, err)
	case c.StrictEgress != 1 || c.DeletedAt != "":
		return pinMatched, nil
	case c.EgressPin != address || seen.String() != address:
		return pinMismatched, nil
	}

	return pinMatched, nil
}

// pinFirstTx pins context contextID to address where it is strict and holds no pin, audited as the
// controller's.
func (a *Allocator) pinFirstTx(ctx context.Context, q state.WriteOps, applicationID, contextID, address, at string,
) error {
	pinned, err := q.PinBrowserContextEgress(ctx, ledgerdb.PinBrowserContextEgressParams{
		ID: contextID, EgressPin: address, EgressPinnedAt: at,
	})
	if err != nil {
		return fmt.Errorf("alloc: pin browser context %s: %w", contextID, err)
	}

	if pinned != 1 {
		return nil
	}

	return a.auditTx(ctx, q, audit{applicationID: applicationID, kind: application.EventContextEgressChanged,
		subject: application.Subject(application.SubjectContext, contextID), actor: application.ActorController,
		detail: "strict true pin none -> strict true pin " + address})
}

// mayPin says session s may pin its strict context: only while it starts, its release not asked, since
// only a start (first, or asked again after a lost answer) is held to a pin.
func mayPin(s *ledgerdb.BrowserSession) bool {
	return browser.State(s.State) == browser.StateStarting && browser.Request(s.Request) != browser.RequestRelease
}
