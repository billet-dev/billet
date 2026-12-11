package alloc

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// AN APPLICATION'S AUDIT (#1029): what was done with its keys, its browser sessions, its
// contexts and its live views' tokens, by whom and from where, recorded in the
// transaction of the action itself, so a record exists if and only if its action
// committed. It is application_events, which already records what was done to the
// application; a record names what it was done to (its subject), the network address the
// request came from (the edge's, carried on the context), and the listed prefix of the
// key that asked. Never a page's content, an input, a value or a credential.

// audit is one record of an application's audit.
type audit struct {
	applicationID, kind, keyID, subject string
	// actor is who acted; empty is the key that asked, or the controller where none did.
	actor string
	// detail is billet's own words for it, never anything a request, a guest or a site
	// wrote.
	detail string
}

// auditTx records r in the transaction of the action it records, from the source ctx
// carries and with the listed prefix of the key that asked: the one r names, or the one
// its actor names as the application's own.
func (a *Allocator) auditTx(ctx context.Context, q state.WriteOps, r audit) error {
	if r.keyID == "" {
		if app, key, ok := application.KeyOfActor(r.actor); ok && app == r.applicationID {
			r.keyID = key
		}
	}

	prefix, err := keyPrefixTx(ctx, q, r.keyID)
	if err != nil {
		return err
	}

	id, err := newLeaseID()
	if err != nil {
		return err
	}

	if err := q.CreateApplicationEvent(ctx, ledgerdb.CreateApplicationEventParams{
		ID: id, At: ts(a.now()), Kind: r.kind, ApplicationID: r.applicationID, KeyID: r.keyID,
		Actor: actorOf(r), Detail: r.detail, Subject: r.subject, Source: application.SourceFrom(ctx),
		KeyPrefix: prefix,
	}); err != nil {
		return fmt.Errorf("alloc: record the %s event: %w", r.kind, err)
	}

	return nil
}

// auditUseTx counts one use in the record that stands for every use of r's tuple (its
// kind, subject, key and source) in the minute of now, in the transaction of the use: the
// first use of a minute makes the record, so it is always recorded, and every later one
// adds to its count rather than writing a row.
func (a *Allocator) auditUseTx(ctx context.Context, q state.WriteOps, r audit) error {
	prefix, err := keyPrefixTx(ctx, q, r.keyID)
	if err != nil {
		return err
	}

	minute := a.now().UTC().Truncate(time.Minute)
	source := application.SourceFrom(ctx)

	if err := q.AddApplicationEventUse(ctx, ledgerdb.AddApplicationEventUseParams{
		ID: auditUseID(r.applicationID, r.kind, r.subject, r.keyID, source, minute), At: ts(minute), Kind: r.kind,
		ApplicationID: r.applicationID, KeyID: r.keyID, Actor: actorOf(r), Subject: r.subject, Source: source,
		KeyPrefix: prefix,
	}); err != nil {
		return fmt.Errorf("alloc: count the %s use: %w", r.kind, err)
	}

	return nil
}

// auditUseID is the id of the record that stands for every use of one tuple in one
// minute: the same tuple and minute always name it, and any other names another.
func auditUseID(applicationID, kind, subject, keyID, source string, minute time.Time) string {
	sum := sha256.Sum256([]byte(applicationID + "\x00" + kind + "\x00" + subject + "\x00" + keyID + "\x00" +
		source + "\x00" + ts(minute)))

	return hex.EncodeToString(sum[:16])
}

// keyPrefixTx is the listed prefix of key id, empty for none or a key no longer held.
func keyPrefixTx(ctx context.Context, q state.ReadOps, id string) (string, error) {
	if id == "" {
		return "", nil
	}

	prefix, err := q.ReadApplicationKeyPrefix(ctx, id)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("alloc: read key %s's prefix: %w", id, err)
	}

	return prefix, nil
}

// actorOf is who r names as acting: as given, or the key that asked, or the controller.
func actorOf(r audit) string {
	switch {
	case r.actor != "":
		return r.actor
	case r.keyID != "":
		return application.ActorKey(r.applicationID, r.keyID)
	default:
		return application.ActorController
	}
}

// AuditRecord is one record of an application's audit.
type AuditRecord struct {
	ID            string
	At            time.Time
	Kind          string
	ApplicationID string
	KeyID         string
	KeyPrefix     string
	Actor         string
	Subject       string
	Source        string
	Detail        string
	// Uses is how many actions the record stands for: one but for a key's use and a
	// live view's opens, each one record a minute for its tuple.
	Uses int64
}

// AuditPlace is a place in the audit's order of (at, id): the export's cursor.
type AuditPlace struct {
	At time.Time
	ID string
}

// AuditRange is at most limit of the audit's records from since and before until, of
// application applicationID or, empty, of every one, after place, in their order.
func (a *Allocator) AuditRange(ctx context.Context, applicationID string, since, until time.Time, after AuditPlace,
	limit int,
) ([]AuditRecord, error) {
	if limit <= 0 {
		return nil, errors.New("alloc: a page of the audit holds at least one record")
	}

	// THE PLACE IS THE RANGE'S ONE LOWER BOUND: its start, before every id there, unless the
	// page is after a record later than it.
	place := AuditPlace{At: since}
	if after.At.After(since) || (after.At.Equal(since) && after.ID != "") {
		place = after
	}

	var out []AuditRecord

	err := a.db.View(ctx, func(q querier) error {
		var (
			rows []ledgerdb.ApplicationEvent
			err  error
		)

		// ONE APPLICATION'S IS READ BY ITS OWN INDEX, never through every application's rows.
		if applicationID == "" {
			rows, err = state.ReadQueries(q).ListApplicationAudit(ctx, ledgerdb.ListApplicationAuditParams{
				AfterAt: ts(place.At), AfterID: place.ID, Until: ts(until), MaxRows: int64(limit),
			})
		} else {
			rows, err = state.ReadQueries(q).ListApplicationAuditOf(ctx, ledgerdb.ListApplicationAuditOfParams{
				ApplicationID: applicationID, AfterAt: ts(place.At), AfterID: place.ID, Until: ts(until),
				MaxRows: int64(limit),
			})
		}

		if err != nil {
			return fmt.Errorf("alloc: read the audit: %w", err)
		}

		out = make([]AuditRecord, 0, len(rows))
		for i := range rows {
			out = append(out, auditFrom(&rows[i]))
		}

		return nil
	})

	return out, err
}

func auditFrom(r *ledgerdb.ApplicationEvent) AuditRecord {
	return AuditRecord{ID: r.ID, At: parseStamp(r.At), Kind: r.Kind, ApplicationID: r.ApplicationID, KeyID: r.KeyID,
		KeyPrefix: r.KeyPrefix, Actor: r.Actor, Subject: r.Subject, Source: r.Source, Detail: r.Detail, Uses: r.Uses}
}

// auditForgetBatch bounds the records one transaction of the retention forgets, so it
// never holds the writer for the whole of a backlog.
const auditForgetBatch = 1000

// ForgetAuditBefore forgets the audit's records from before before, in bounded batches,
// but never the record of a standing application's registration, of a standing key's
// making, or of a standing application's latest quotas or allowed hosts (#1031), and answers
// how many it forgot.
// A cutoff later than config.MinAuditRetention ago is refused, never read as "forget
// everything".
func (a *Allocator) ForgetAuditBefore(ctx context.Context, before time.Time) (int64, error) {
	now := a.now()
	if before.After(now.Add(-config.MinAuditRetention)) {
		return 0, fmt.Errorf("alloc: the audit is kept at least %s; refusing to forget what is younger",
			config.MinAuditRetention)
	}

	var forgot int64

	for ctx.Err() == nil {
		var n int64

		err := a.db.Tx(ctx, func(tx *sql.Tx) error {
			var err error

			n, err = state.WriteQueries(tx).ForgetApplicationAuditBefore(ctx,
				ledgerdb.ForgetApplicationAuditBeforeParams{Before: ts(before), Now: ts(now),
					MaxRows: auditForgetBatch})
			if err != nil {
				return fmt.Errorf("alloc: forget the audit before %s: %w", ts(before), err)
			}

			return nil
		})
		if err != nil {
			return forgot, err
		}

		forgot += n

		if n < auditForgetBatch {
			return forgot, nil
		}
	}

	return forgot, ctx.Err()
}

// KeyUse is how many times, in one minute, one key of an application asked one route of
// the API by one method from one source, and was answered one status.
type KeyUse struct {
	ApplicationID, KeyID, Method, Route, Source string
	Status                                      int
	Minute                                      time.Time
	Uses                                        int64
}

// The packed record of a key's use (RecordApplicationKeyUses): its widths, and how many
// a statement carries.
const (
	keyUseIDWidth      = 32
	keyUseAtWidth      = 30
	keyUseSubjectWidth = 160
	keyUseDetailWidth  = 16
	keyUseSourceWidth  = application.SourceWidth
	keyUseCountWidth   = 19
	keyUseRowWidth     = keyUseIDWidth + keyUseAtWidth + 2*32 + keyUseSubjectWidth + keyUseDetailWidth +
		keyUseSourceWidth + keyUseCountWidth
	keyUsesAStatement = 256
)

// RecordKeyUses adds keys' uses to the audit, each to the record of its tuple and minute,
// in transactions of at most keyUsesAStatement records each, so no write holds the
// ledger's writer for a whole flush, and answers how many uses it recorded. A use that
// does not fit the record (an id that is not billet's, a route or source past its width)
// is left out, never written, and never keeps the others from theirs; a batch that fails
// ends the write with its error, the batches before it recorded.
func (a *Allocator) RecordKeyUses(ctx context.Context, uses []KeyUse) (int64, error) {
	fits := make([]KeyUse, 0, len(uses))

	for _, u := range uses {
		if keyUseFits(u) == nil {
			fits = append(fits, u)
		}
	}

	var recorded int64

	for start := 0; start < len(fits); start += keyUsesAStatement {
		batch := fits[start:min(start+keyUsesAStatement, len(fits))]

		packed, err := packKeyUses(batch)
		if err != nil {
			return recorded, err
		}

		if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
			if err := state.WriteQueries(tx).RecordApplicationKeyUses(ctx, ledgerdb.RecordApplicationKeyUsesParams{
				Packed: packed, RowCount: int64(len(batch))}); err != nil {
				return fmt.Errorf("alloc: record %d keys' uses: %w", len(batch), err)
			}

			return nil
		}); err != nil {
			return recorded, err
		}

		for _, u := range batch {
			recorded += u.Uses
		}
	}

	return recorded, nil
}

// printableASCII says s is printable ASCII alone: the packed record pads each field by
// characters and is cut by bytes, so a byte past ASCII would move every field after it.
func printableASCII(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}

	return true
}

// keyUseFits says u fits the record of a key's use, or why it does not.
func keyUseFits(u KeyUse) error {
	subject := application.Subject(application.SubjectRoute, u.Route)
	detail := u.Method + " " + strconv.Itoa(u.Status)

	switch {
	case !edgeSessionID.MatchString(u.ApplicationID) || !edgeSessionID.MatchString(u.KeyID):
		return errors.New("alloc: a key's use names its application and key by their ids")
	case len(subject) > keyUseSubjectWidth || !printableASCII(subject) || strings.TrimRight(subject, " ") != subject:
		return errors.New("alloc: a key's use names a route the audit does not keep")
	case len(detail) > keyUseDetailWidth || !printableASCII(detail) || u.Status < 100 || u.Status > 999:
		return errors.New("alloc: a key's use names a method or status the audit does not keep")
	case len(u.Source) > keyUseSourceWidth || !printableASCII(u.Source) || strings.Contains(u.Source, " "):
		return errors.New("alloc: a key's use names a source the audit does not keep")
	case u.Uses <= 0:
		return errors.New("alloc: a key's use counts at least one")
	}

	return nil
}

// packKeyUses is uses as RecordApplicationKeyUses reads them.
func packKeyUses(uses []KeyUse) (string, error) {
	var b strings.Builder

	b.Grow(len(uses) * keyUseRowWidth)

	for _, u := range uses {
		if err := keyUseFits(u); err != nil {
			return "", err
		}

		subject := application.Subject(application.SubjectRoute, u.Route)
		detail := u.Method + " " + strconv.Itoa(u.Status)
		minute := u.Minute.UTC().Truncate(time.Minute)
		id := auditUseID(u.ApplicationID, application.EventKeyUsed, subject, u.KeyID, u.Source+" "+detail, minute)

		fmt.Fprintf(&b, "%s%s%s%s%-*s%-*s%-*s%0*d", id, ts(minute), u.ApplicationID, u.KeyID,
			keyUseSubjectWidth, subject, keyUseDetailWidth, detail, keyUseSourceWidth, u.Source,
			keyUseCountWidth, u.Uses)
	}

	if b.Len() != len(uses)*keyUseRowWidth {
		return "", fmt.Errorf("alloc: %d keys' uses packed to %d characters, not %d a record", len(uses), b.Len(),
			keyUseRowWidth)
	}

	return b.String(), nil
}
