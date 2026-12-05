package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/webauth"
)

// fakeAudit answers its records after the place it is asked, at most limit, and records
// what it was asked.
type fakeAudit struct {
	mu      sync.Mutex
	records []alloc.AuditRecord
	asked   []auditAsk
}

type auditAsk struct {
	applicationID string
	since, until  time.Time
	after         alloc.AuditPlace
	limit         int
}

func (f *fakeAudit) AuditRange(_ context.Context, applicationID string, since, until time.Time,
	after alloc.AuditPlace, limit int,
) ([]alloc.AuditRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.asked = append(f.asked, auditAsk{applicationID, since, until, after, limit})

	// EVERY RECORD AFTER THE PLACE, whoever's: the route's own check of each record's
	// application is what these tests hold.
	var out []alloc.AuditRecord

	for _, r := range f.records {
		if (r.At.After(after.At) || (r.At.Equal(after.At) && r.ID > after.ID)) && len(out) < limit {
			out = append(out, r)
		}
	}

	return out, nil
}

func auditAPI(t *testing.T, audit api.Audit) *api.API {
	t.Helper()

	opts := []api.Option{}
	if audit != nil {
		opts = append(opts, api.WithAudit(audit))
	}

	a, err := api.New(&fakeJobs{}, backend(), nil, &fakeApplications{}, func() time.Time { return now }, opts...)
	if err != nil {
		t.Fatal(err)
	}

	return a
}

func auditList(t *testing.T, body []byte) api.AuditList {
	t.Helper()

	var l api.AuditList
	if err := json.Unmarshal(body, &l); err != nil {
		t.Fatalf("not an audit page: %v\n%s", err, body)
	}

	return l
}

func auditTarget(q url.Values) string { return "/api/v1/audit?" + q.Encode() }

func record(id string, at time.Time, actor string) alloc.AuditRecord {
	return alloc.AuditRecord{ID: id, At: at, Kind: application.EventSessionStarted, ApplicationID: wsID(7),
		KeyID: wsID(8), KeyPrefix: "bak_abcdefgh", Actor: actor, Subject: "session:" + wsID(1),
		Source: "203.0.113.7", Detail: "operator's words", Uses: 1}
}

// AN APPLICATION READS ITS AUDIT WITH A KEY CARRYING audit:read, its own alone, a page at
// a time over its range, each record's actor a class and never an operator's account on
// the host, and never a record's detail.
func TestAnApplicationReadsItsAuditByARangeOfTime(t *testing.T) {
	t.Parallel()

	since := now.Add(-time.Hour)
	f := &fakeAudit{records: []alloc.AuditRecord{
		record(strings.Repeat("1", 32), since.Add(time.Minute), "application "+wsID(7)+" key "+wsID(8)),
		record(strings.Repeat("2", 32), since.Add(2*time.Minute), "operator alice"),
		record(strings.Repeat("3", 32), since.Add(3*time.Minute), application.ActorController),
	}}
	a := auditAPI(t, f)
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeAuditRead)

	q := url.Values{"since": {since.Format(time.RFC3339)}, "limit": {"2"}}

	code, body := get(t, a, g, "/api/v1/audit", auditTarget(q))
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}

	page := auditList(t, body)
	if len(page.Records) != 2 || page.Next == "" || page.Records[0].Actor != "application" ||
		page.Records[1].Actor != "operator" || page.Records[0].KeyPrefix != "bak_abcdefgh" ||
		page.Records[0].Source != "203.0.113.7" || strings.Contains(string(body), "alice") ||
		strings.Contains(string(body), "operator's words") {
		t.Fatalf("the first page answered %s", body)
	}

	// THE RANGE'S END, ABSENT, IS THE SETTLED PAST: what may still be counted is never
	// answered.
	if ask := f.asked[0]; ask.applicationID != wsID(7) || !ask.since.Equal(since) ||
		!ask.until.Equal(now.Add(-application.AuditSettle)) || ask.limit != 2 {
		t.Fatalf("the audit was asked %+v", ask)
	}

	q.Set("cursor", page.Next)

	code, body = get(t, a, g, "/api/v1/audit", auditTarget(q))
	if next := auditList(t, body); code != http.StatusOK || len(next.Records) != 1 ||
		next.Records[0].Actor != "controller" || next.Next != "" {
		t.Fatalf("the next page answered %d %s", code, body)
	}

	if ask := f.asked[1]; ask.after.ID != strings.Repeat("2", 32) || !ask.after.At.Equal(since.Add(2*time.Minute)) {
		t.Fatalf("the next page was asked after %+v", ask.after)
	}

	// A CURSOR IS ITS RANGE'S ALONE, and one it did not hand out is refused.
	for name, cursor := range map[string]string{"another range": page.Next, "forged": "AAAA" + page.Next[4:]} {
		other := url.Values{"since": {since.Add(time.Second).Format(time.RFC3339)}, "cursor": {cursor}}
		if name == "forged" {
			other.Set("since", since.Format(time.RFC3339))
		}

		if code, body := get(t, a, g, "/api/v1/audit", auditTarget(other)); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
}

// THE AUDIT'S RANGE IS HELD TO WHAT IS WHOLE AND MAKES SENSE, and refused otherwise before
// anything is read.
func TestAnAuditRangeIsRefusedWhereItIsNotWhole(t *testing.T) {
	t.Parallel()

	f := &fakeAudit{}
	a := auditAPI(t, f)
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeAuditRead)
	since := now.Add(-time.Hour).Format(time.RFC3339)

	for name, q := range map[string]url.Values{
		"no start":             {},
		"a start not RFC 3339": {"since": {"yesterday"}},
		"an end not yet whole": {"since": {since}, "until": {now.Format(time.RFC3339)}},
		"an end before start":  {"since": {since}, "until": {now.Add(-2 * time.Hour).Format(time.RFC3339)}},
		"a limit past 500":     {"since": {since}, "limit": {"501"}},
		"a limit of none":      {"since": {since}, "limit": {"0"}},
	} {
		if code, body := get(t, a, g, "/api/v1/audit", auditTarget(q)); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}

	if len(f.asked) != 0 {
		t.Fatalf("a refused range read the audit %d times", len(f.asked))
	}
}

// THE AUDIT IS A KEY'S WITH audit:read ALONE, never a person's; another application's
// record is could-not-tell; and where the edge takes no key it is not offered.
func TestTheAuditIsAKeysWithItsScopeAlone(t *testing.T) {
	t.Parallel()

	since := url.Values{"since": {now.Add(-time.Hour).Format(time.RFC3339)}}

	other := record(strings.Repeat("9", 32), now.Add(-30*time.Minute), "operator")
	other.ApplicationID = wsID(9)

	a := auditAPI(t, &fakeAudit{records: []alloc.AuditRecord{other}})

	for name, c := range map[string]struct {
		g    *webauth.Grant
		want int
	}{
		"a key without audit:read": {keyGrant(t, wsID(7), wsID(8), webauth.ScopeEventsRead), http.StatusForbidden},
		"a person":                 {person(t, ""), http.StatusForbidden},
		"another's record":         {keyGrant(t, wsID(7), wsID(8), webauth.ScopeAuditRead), http.StatusServiceUnavailable},
	} {
		code, body := get(t, a, c.g, "/api/v1/audit", auditTarget(since))
		if code != c.want || strings.Contains(string(body), strings.Repeat("9", 32)) {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}

	if code, _ := get(t, auditAPI(t, nil), keyGrant(t, wsID(7), wsID(8), webauth.ScopeAuditRead), "/api/v1/audit",
		auditTarget(since)); code != http.StatusNotImplemented {
		t.Errorf("an edge with no audit answered %d", code)
	}
}
