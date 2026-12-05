package fleetops

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/cli"
)

// AN APPLICATION'S AUDIT, EXPORTED BY ITS OPERATOR (#1029): every record of a range of
// time, of one application or of all, one JSON object a line, with whom it names as
// acting (an operator by their account on this host) and billet's own words for it.

var applicationAuditUsage = "usage: billet applications audit [<application>] --since <time or span> " +
	"[--until <time or span>] [--limit N]: --since and --until are RFC 3339 times, or spans back from now such " +
	"as 24h or 7d; --until is at most " + application.AuditSettleWords + " ago, absent " +
	application.AuditSettleWords + " ago"

// auditExportPage is how many records a read of the export takes at once.
const auditExportPage = 500

// auditJSON is one record of the audit as the export prints it.
type auditJSON struct {
	ID            string `json:"id"`
	At            string `json:"at"`
	Kind          string `json:"kind"`
	ApplicationID string `json:"application_id"`
	Subject       string `json:"subject,omitempty"`
	KeyID         string `json:"key_id,omitempty"`
	KeyPrefix     string `json:"key_prefix,omitempty"`
	Actor         string `json:"actor"`
	Source        string `json:"source,omitempty"`
	Detail        string `json:"detail,omitempty"`
	Uses          int64  `json:"uses"`
}

func cmdApplicationsAudit(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet applications audit", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	sinceText := fs.String("since", "", "the range's start: an RFC 3339 time, or a span back from now (24h, 7d)")
	untilText := fs.String("until", "", "the range's end, exclusive, at most "+application.AuditSettleWords+
		" ago: a time or a span; absent, "+application.AuditSettleWords+" ago")
	limit := fs.Int("limit", 0, "print at most this many records, and fail if the range holds more; absent, all")

	named, err := cli.ParseWithName(fs, args)

	switch {
	case errors.Is(err, flag.ErrHelp):
		return err
	case err != nil:
		return fmt.Errorf("%w; %s", err, applicationAuditUsage)
	case *sinceText == "":
		return errors.New(applicationAuditUsage)
	case *limit < 0:
		return errors.New("--limit is at least 1, or absent for every record")
	}

	now := time.Now()
	settled := now.Add(-application.AuditSettle)

	since, err := auditTime(*sinceText, now)
	if err != nil {
		return fmt.Errorf("--since: %w", err)
	}

	until := settled

	if *untilText != "" {
		if until, err = auditTime(*untilText, now); err != nil {
			return fmt.Errorf("--until: %w", err)
		}

		if until.After(settled) {
			return fmt.Errorf("--until is at most %s ago: the last minutes' counts are still being written",
				application.AuditSettle)
		}
	}

	if !since.Before(until) {
		return errors.New("--since is before --until")
	}

	_, a, closeDB, err := openApplications(ctx, env, *cfgPath, forReading)
	if err != nil {
		return err
	}
	defer closeDB()

	applicationID := ""

	if named != "" {
		ap, err := applicationNamed(ctx, a, named)
		if err != nil {
			return err
		}

		applicationID = ap.ID
	}

	return exportAudit(ctx, env, a, applicationID, since, until, *limit)
}

// exportAudit prints the records of the range, in their order, a page at a time: every
// one, or with a limit at most that many, failing where the range holds more, so an
// export cut short never reads as the whole range.
func exportAudit(ctx context.Context, env cli.Env, a *alloc.Allocator, applicationID string, since,
	until time.Time, limit int,
) error {
	enc := json.NewEncoder(env.Stdout)

	var after alloc.AuditPlace

	for printed := 0; ; {
		want := auditExportPage
		if limit > 0 {
			want = min(auditExportPage, limit-printed)
		}

		if want == 0 {
			more, err := a.AuditRange(ctx, applicationID, since, until, after, 1)
			if err != nil {
				return err
			}

			if len(more) > 0 {
				return fmt.Errorf("printed %d records, the --limit; the range holds more from %s: narrow it, or "+
					"raise or drop --limit", printed, more[0].At.UTC().Format(time.RFC3339Nano))
			}

			return nil
		}

		page, err := a.AuditRange(ctx, applicationID, since, until, after, want)
		if err != nil {
			return err
		}

		for i := range page {
			r := &page[i]
			if err := enc.Encode(auditJSON{ID: r.ID, At: r.At.UTC().Format(time.RFC3339Nano), Kind: r.Kind,
				ApplicationID: r.ApplicationID, Subject: r.Subject, KeyID: r.KeyID, KeyPrefix: r.KeyPrefix,
				Actor: r.Actor, Source: r.Source, Detail: r.Detail, Uses: r.Uses}); err != nil {
				return fmt.Errorf("write the audit: %w", err)
			}
		}

		printed += len(page)

		if len(page) < want {
			return nil
		}

		last := &page[len(page)-1]
		after = alloc.AuditPlace{At: last.At, ID: last.ID}
	}
}

// auditTime is s as an RFC 3339 time, or a span back from now.
func auditTime(s string, now time.Time) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}

	d, err := cli.ParseSpan(s)
	if err != nil {
		return time.Time{}, errors.New("an RFC 3339 time, or a span back from now such as 24h or 7d")
	}

	return now.Add(-d), nil
}
