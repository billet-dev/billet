package alloc

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/browser"
)

// auditOf is every record of app's audit, in their order.
func auditOf(t *testing.T, a *Allocator, appID string) []AuditRecord {
	t.Helper()

	got, err := a.AuditRange(t.Context(), appID, time.Time{}, time.Now().Add(1000*time.Hour), AuditPlace{}, 1000)
	if err != nil {
		t.Fatalf("AuditRange: %v", err)
	}

	return got
}

// recordsOf is the records of kind among records.
func recordsOf(records []AuditRecord, kind string) []AuditRecord {
	var out []AuditRecord

	for i := range records {
		if records[i].Kind == kind {
			out = append(out, records[i])
		}
	}

	return out
}

// EACH LISTED ACTION LEAVES EXACTLY ONE RECORD (#1029), in the transaction of the action:
// a context's creation, read, write and deletion; a session's start and end; a live
// view's token minted, opened and revoked. Each names what it was done to, the source the
// request came from, and the listed prefix of the key that asked; the controller's own
// actions name the controller and no source. A token's opens are one record a minute,
// counted, its first always recorded; a revocation repeated records nothing more.
func TestEachAuditedActionLeavesExactlyOneRecord(t *testing.T) {
	// THE CLOCK IS PINNED, so the opens below fall in the minutes they are meant to.
	now := time.Now().UTC().Truncate(time.Minute).Add(10 * time.Second)
	a, epoch := newContextAllocator(t, func() time.Time { return now })
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)

	key, err := a.CreateApplicationKey(t.Context(), keyFor(app, "auditor", "browser:contexts", "browser:sessions"))
	if err != nil {
		t.Fatalf("CreateApplicationKey: %v", err)
	}

	const source, elsewhere = "203.0.113.7", "2001:db8::9"

	ctx := application.WithSource(t.Context(), source)
	byKey := application.ActorKey(app.ID, key.ID)

	// A CONTEXT CREATED, its user's own words (its external id) a sentinel the audit
	// must never carry.
	c, err := a.CreateBrowserContext(ctx, BrowserContextRequest{ApplicationID: app.ID, KeyID: key.ID,
		ExternalID: "user-s3ntinel", Chosen: chosenIdentity})
	if err != nil {
		t.Fatalf("CreateBrowserContext: %v", err)
	}

	dk := withDataKey(t, a, ring, keyID, c.ID)

	// A PERSISTING SESSION STARTED, SAVED (the context written) AND ENDED.
	req := contextSessionRequest(t, a, app, g, c.ID, true)
	req.KeyID = key.ID

	first, compute, err := a.CreateBrowserSession(ctx, req)
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	launchedAndRunning(t, a, compute.ID, compute.Epoch)

	if err := a.MarkBrowserStarted(t.Context(), first.ID, first.Epoch, BrowserStarted{Launch: "l1",
		Product: chrome158, Identity: pinnedIdentity}); err != nil {
		t.Fatalf("MarkBrowserStarted: %v", err)
	}

	v := savedVersion(t, a, sessionOf(t, a, first.ID), dk.ID)

	if err := a.MarkContextVersionReady(t.Context(), v.ID, 4096, dk.ID); err != nil {
		t.Fatalf("MarkContextVersionReady: %v", err)
	}

	endedSession(t, a, sessionOf(t, a, first.ID))

	// A SESSION STARTED FROM ITS SAVED VERSION: the context read.
	again := contextSessionRequest(t, a, app, g, c.ID, false)
	again.KeyID = key.ID

	second, compute, err := a.CreateBrowserSession(ctx, again)
	if err != nil {
		t.Fatalf("CreateBrowserSession from the saved version: %v", err)
	}

	launchedAndRunning(t, a, compute.ID, compute.Epoch)

	if err := a.MarkBrowserStarted(t.Context(), second.ID, second.Epoch, BrowserStarted{Launch: "l2",
		Product: chrome158, Identity: pinnedIdentity}); err != nil {
		t.Fatalf("MarkBrowserStarted: %v", err)
	}

	// A LIVE VIEW'S TOKEN MINTED; OPENED TWICE FROM ONE SOURCE AND ONCE FROM ANOTHER IN ONE
	// MINUTE, AND ONCE MORE IN THE NEXT; AND REVOKED TWICE.
	view, err := a.MintBrowserLiveView(ctx, NewBrowserLiveView{SessionID: second.ID, ApplicationID: app.ID,
		KeyID: key.ID, Mode: browser.ViewInput, Hash: hashOf("view-s3ntinel"), TTL: browser.DefaultViewTTL,
		Contexts: true})
	if err != nil {
		t.Fatalf("MintBrowserLiveView: %v", err)
	}

	minute := now.Truncate(time.Minute)

	for _, open := range []struct {
		source string
		at     time.Duration
	}{{source, 0}, {source, 20 * time.Second}, {elsewhere, 30 * time.Second}, {source, 60 * time.Second}} {
		now = minute.Add(10*time.Second + open.at)

		if err := a.MarkBrowserViewOpened(application.WithSource(t.Context(), open.source), app.ID, view.ID,
			second.ID); err != nil {
			t.Fatalf("MarkBrowserViewOpened: %v", err)
		}
	}

	for range 2 {
		if _, err := a.RevokeBrowserLiveView(ctx, view.ID, app.ID, key.ID, byKey); err != nil {
			t.Fatalf("RevokeBrowserLiveView: %v", err)
		}
	}

	// ANOTHER CONTEXT CREATED AND DELETED, its external id a sentinel of its own.
	gone, err := a.CreateBrowserContext(ctx, BrowserContextRequest{ApplicationID: app.ID, KeyID: key.ID,
		ExternalID: "user-s3ntinel-deleted", Chosen: chosenIdentity})
	if err != nil {
		t.Fatalf("CreateBrowserContext: %v", err)
	}

	if _, err := a.DeleteBrowserContextOf(ctx, app.ID, gone.ID, byKey); err != nil {
		t.Fatalf("DeleteBrowserContextOf: %v", err)
	}

	// THE SECOND SESSION'S RELEASE ASKED BY THE KEY, TWICE: the first ask recorded.
	for range 2 {
		if err := a.RequestBrowserRelease(ctx, second.ID, browser.ReleaseExplicit, byKey); err != nil {
			t.Fatalf("RequestBrowserRelease: %v", err)
		}
	}

	got := auditOf(t, a, app.ID)

	session := func(id string) string { return application.Subject(application.SubjectSession, id) }
	context := func(id string) string { return application.Subject(application.SubjectContext, id) }
	viewed := application.Subject(application.SubjectLiveView, view.ID)

	const (
		byApp  = application.ActorClassApplication
		byView = application.ActorClassLiveView
		byCtl  = application.ActorClassController
	)

	for _, want := range []struct {
		kind, subject string
		// source is where the request came from; the controller's own records name none.
		source string
		// class is who acted, and key the key the record names, its prefix with it.
		class, key string
		at         time.Time
		uses       int64
	}{
		{application.EventContextCreated, context(c.ID), source, byApp, key.ID, time.Time{}, 1},
		{application.EventContextCreated, context(gone.ID), source, byApp, key.ID, time.Time{}, 1},
		{application.EventSessionStarted, session(first.ID), source, byApp, key.ID, time.Time{}, 1},
		{application.EventSessionStarted, session(second.ID), source, byApp, key.ID, time.Time{}, 1},
		{application.EventContextWritten, context(c.ID), "", byCtl, "", time.Time{}, 1},
		{application.EventSessionEnded, session(first.ID), "", byCtl, "", time.Time{}, 1},
		{application.EventContextRead, context(c.ID), source, byApp, key.ID, time.Time{}, 1},
		{application.EventLiveViewMinted, viewed, source, byApp, key.ID, time.Time{}, 1},
		{application.EventLiveViewOpened, viewed, source, byView, key.ID, minute, 2},
		{application.EventLiveViewOpened, viewed, elsewhere, byView, key.ID, minute, 1},
		{application.EventLiveViewOpened, viewed, source, byView, key.ID, minute.Add(time.Minute), 1},
		{application.EventLiveViewRevoked, viewed, source, byApp, key.ID, time.Time{}, 1},
		{application.EventContextDeleted, context(gone.ID), source, byApp, key.ID, time.Time{}, 1},
		{application.EventSessionReleaseAsked, session(second.ID), source, byApp, key.ID, time.Time{}, 1},
	} {
		var matched []AuditRecord

		of := recordsOf(got, want.kind)

		for i := range of {
			r := &of[i]
			if r.Subject == want.subject && r.Source == want.source && (want.at.IsZero() || r.At.Equal(want.at)) {
				matched = append(matched, *r)
			}
		}

		if len(matched) != 1 {
			t.Errorf("%s of %s from %q at %v left %d records, want one", want.kind, want.subject, want.source,
				want.at, len(matched))

			continue
		}

		r := matched[0]
		prefix := ""

		if want.key != "" {
			prefix = key.Prefix
		}

		switch {
		case r.Uses != want.uses:
			t.Errorf("%s of %s counts %d uses, want %d", want.kind, want.subject, r.Uses, want.uses)
		case r.KeyID != want.key || r.KeyPrefix != prefix:
			t.Errorf("%s of %s names key %q (%q); want %q (%q)", want.kind, want.subject, r.KeyID, r.KeyPrefix,
				want.key, prefix)
		case application.ActorClass(r.Actor) != want.class:
			t.Errorf("%s of %s was done by %q; want one of the class %s", want.kind, want.subject, r.Actor,
				want.class)
		}
	}

	// AND NOTHING ELSE: every record is one above, or the application's registration or
	// the key's making.
	if len(got) != 14+2 || len(recordsOf(got, application.EventCreated)) != 1 ||
		len(recordsOf(got, application.EventKeyCreated)) != 1 {
		t.Errorf("the audit holds %d records; want the 14 above, the application's registration and the "+
			"key's making", len(got))
	}

	// NOTHING OF THE APPLICATION'S USER, ITS TOKEN OR WHAT A SESSION WAS ASKED.
	for i := range got {
		r := &got[i]
		rendered := reflect.ValueOf(*r)

		for i := range rendered.NumField() {
			field, ok := rendered.Field(i).Interface().(string)
			if ok && (strings.Contains(field, "s3ntinel") || strings.Contains(field, hashOf("view-s3ntinel")) ||
				strings.Contains(field, "locale")) {
				t.Errorf("a %s record carries %q in %s", r.Kind, field, rendered.Type().Field(i).Name)
			}
		}
	}
}

// A KEY'S OWN RECORDS NAME IT AS THEIR SUBJECT, with its listed prefix: never the key.
func TestAKeysRecordsNameItAndItsPrefix(t *testing.T) {
	a, _ := newBrowserAllocator(t, nil)
	app := newApp(t, a)

	n := keyFor(app, "named")

	key, err := a.CreateApplicationKey(application.WithSource(t.Context(), "198.51.100.2"), n)
	if err != nil {
		t.Fatalf("CreateApplicationKey: %v", err)
	}

	created := recordsOf(auditOf(t, a, app.ID), application.EventKeyCreated)
	if len(created) != 1 || created[0].Subject != application.Subject(application.SubjectKey, key.ID) ||
		created[0].KeyPrefix != key.Prefix || created[0].Source != "198.51.100.2" ||
		strings.Contains(created[0].Detail, n.Hash) {
		t.Fatalf("a key's making recorded %+v", created)
	}
}

// A KEY'S USES ARE ONE RECORD A MINUTE FOR EACH KEY, ROUTE, METHOD, STATUS AND SOURCE,
// counted across writes: a later write of the same minute adds to its count, another key,
// route, status or minute is a record of its own, and each names the route by its
// pattern and the key by its listed prefix. More uses than one statement carries are all
// written, and each write answers how many uses it recorded.
func TestAKeysUsesAreOneRecordAMinuteForEachTuple(t *testing.T) {
	a, _ := newBrowserAllocator(t, nil)
	app := newApp(t, a)

	key, err := a.CreateApplicationKey(t.Context(), keyFor(app, "user"))
	if err != nil {
		t.Fatalf("CreateApplicationKey: %v", err)
	}

	another, err := a.CreateApplicationKey(t.Context(), keyFor(app, "another"))
	if err != nil {
		t.Fatalf("CreateApplicationKey: %v", err)
	}

	minute := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	use := KeyUse{ApplicationID: app.ID, KeyID: key.ID, Method: "GET", Route: "GET /api/v1/browser/sessions/{id}",
		Source: "203.0.113.7", Status: 200, Minute: minute.Add(17 * time.Second), Uses: 3}

	refused := use
	refused.Status = 404
	later := use
	later.Minute = minute.Add(time.Minute)
	byAnother := use
	byAnother.KeyID = another.ID
	elsewhere := use
	elsewhere.Route = "GET /api/v1/application"

	for _, batch := range [][]KeyUse{{use, refused}, {use}, {later, byAnother, elsewhere}} {
		n, err := a.RecordKeyUses(t.Context(), batch)
		if err != nil || n != int64(3*len(batch)) {
			t.Fatalf("RecordKeyUses of %d tuples recorded %d uses, %v", len(batch), n, err)
		}
	}

	got := recordsOf(auditOf(t, a, app.ID), application.EventKeyUsed)
	if len(got) != 5 {
		t.Fatalf("recorded %d key uses: %+v", len(got), got)
	}

	byTuple := map[string]AuditRecord{}
	for i := range got {
		byTuple[got[i].KeyID+" "+got[i].Subject+" "+got[i].Detail+" "+ts(got[i].At)] = got[i]
	}

	route := "route:" + use.Route

	ok := byTuple[key.ID+" "+route+" GET 200 "+ts(minute)]
	if ok.Uses != 6 || ok.KeyPrefix != key.Prefix || ok.Source != "203.0.113.7" || !ok.At.Equal(minute) ||
		application.ActorClass(ok.Actor) != application.ActorClassApplication {
		t.Errorf("the minute's answered uses read %+v; want six, by the route's pattern", ok)
	}

	for tuple, uses := range map[string]int64{
		key.ID + " " + route + " GET 404 " + ts(minute):                  3,
		key.ID + " " + route + " GET 200 " + ts(minute.Add(time.Minute)): 3,
		another.ID + " " + route + " GET 200 " + ts(minute):              3,
		key.ID + " route:GET /api/v1/application GET 200 " + ts(minute):  3,
	} {
		if r := byTuple[tuple]; r.Uses != uses {
			t.Errorf("%s read %+v; want %d uses", tuple, r, uses)
		}
	}

	if r := byTuple[another.ID+" "+route+" GET 200 "+ts(minute)]; r.KeyPrefix != another.Prefix {
		t.Errorf("another key's uses name the prefix %q; want %q", r.KeyPrefix, another.Prefix)
	}

	// MORE THAN A STATEMENT CARRIES, each its own source.
	many := make([]KeyUse, 0, keyUsesAStatement+44)
	for i := range keyUsesAStatement + 44 {
		u := use
		u.Minute = minute.Add(2 * time.Hour)
		u.Source = "10.0." + strconv.Itoa(i/256) + "." + strconv.Itoa(i%256)
		many = append(many, u)
	}

	if n, err := a.RecordKeyUses(t.Context(), many); err != nil || n != int64(3*len(many)) {
		t.Fatalf("RecordKeyUses of %d recorded %d, %v", len(many), n, err)
	}

	if got := recordsOf(auditOf(t, a, app.ID), application.EventKeyUsed); len(got) != 5+len(many) {
		t.Fatalf("recorded %d key uses, want %d", len(got), 5+len(many))
	}
}

// WHAT THE RECORD OF A KEY'S USE DOES NOT KEEP IS LEFT OUT, never cut short, each for its
// own reason; and it keeps no other use beside it from its record.
func TestAKeysUseTheRecordDoesNotKeepIsLeftOut(t *testing.T) {
	a, _ := newBrowserAllocator(t, nil)
	app := newApp(t, a)

	key, err := a.CreateApplicationKey(t.Context(), keyFor(app, "user"))
	if err != nil {
		t.Fatalf("CreateApplicationKey: %v", err)
	}

	use := KeyUse{ApplicationID: app.ID, KeyID: key.ID, Method: "GET", Route: "GET /api/v1/application",
		Source: "203.0.113.7", Status: 200, Minute: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC), Uses: 1}

	cases := map[string]struct {
		edit func(*KeyUse)
		want string
	}{
		"a route past its width": {func(u *KeyUse) { u.Route = strings.Repeat("r", keyUseSubjectWidth) },
			"names a route the audit does not keep"},
		"a route with a newline": {func(u *KeyUse) { u.Route = "GET /a\n" }, "names a route the audit does not keep"},
		"a route past ASCII":     {func(u *KeyUse) { u.Route = "GET /caf\u00e9" }, "names a route the audit does not keep"},
		"a source past ASCII":    {func(u *KeyUse) { u.Source = "203.0.113.\u0661" }, "names a source"},
		"a method past ASCII":    {func(u *KeyUse) { u.Method = "G\u00c9T" }, "a method or status"},
		"a key that is no id":    {func(u *KeyUse) { u.KeyID = strings.Repeat("Z", 32) }, "by their ids"},
		"an application no id":   {func(u *KeyUse) { u.ApplicationID = strings.Repeat("Z", 32) }, "by their ids"},
		"a source with a space":  {func(u *KeyUse) { u.Source = "203.0.113.7 x" }, "names a source"},
		"a source past its width": {func(u *KeyUse) { u.Source = strings.Repeat("f", application.SourceWidth+1) },
			"names a source"},
		"no uses":             {func(u *KeyUse) { u.Uses = 0 }, "counts at least one"},
		"a status past three": {func(u *KeyUse) { u.Status = 1000 }, "a method or status"},
		"a status below 100":  {func(u *KeyUse) { u.Status = 99 }, "a method or status"},
		"a method too long":   {func(u *KeyUse) { u.Method = strings.Repeat("M", keyUseDetailWidth) }, "a method or status"},
	}

	for name, c := range cases {
		u := use
		c.edit(&u)

		if err := keyUseFits(u); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v; want one saying %q", name, err, c.want)
		}

		n, err := a.RecordKeyUses(t.Context(), []KeyUse{u, use})
		if err != nil || n != 1 {
			t.Errorf("%s beside a use that fits recorded %d, %v; want the one that fits", name, n, err)
		}
	}

	// THE ONE THAT FITS, ONCE A CASE, AND NOTHING ELSE.
	if got := recordsOf(auditOf(t, a, app.ID), application.EventKeyUsed); len(got) != 1 ||
		got[0].Uses != int64(len(cases)) {
		t.Fatalf("recorded %+v; want the use that fits, %d times, alone", got, len(cases))
	}

	if err := keyUseFits(use); err != nil {
		t.Fatalf("a use that fits: %v", err)
	}
}

// AN EXPORT'S PAGES READ EVERY RECORD OF ITS RANGE ONCE, IN ORDER, even where a minute's
// records share their time: the range from its start and before its end, one
// application's or every one's, a page after the last.
func TestTheAuditIsPagedByTimeAndID(t *testing.T) {
	a, _ := newBrowserAllocator(t, nil)
	app := newApp(t, a)

	other, err := a.CreateApplication(t.Context(), NewApplication{Name: "other",
		Owner:  ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas: appQuotas, Ceilings: appCeilings, By: "operator ops"})
	if err != nil {
		t.Fatal(err)
	}

	key, err := a.CreateApplicationKey(t.Context(), keyFor(app, "user"))
	if err != nil {
		t.Fatal(err)
	}

	otherKey, err := a.CreateApplicationKey(t.Context(), keyFor(other, "other-user"))
	if err != nil {
		t.Fatal(err)
	}

	// LONG BEFORE ANY RUN, so no record the allocator's real clock stamps falls in a range.
	minute := time.Date(2020, 3, 1, 12, 0, 0, 0, time.UTC)

	var uses []KeyUse

	for i := range 7 {
		uses = append(uses, KeyUse{ApplicationID: app.ID, KeyID: key.ID, Method: "GET", Route: "r", Status: 200,
			Source: "10.0.0." + strconv.Itoa(i), Minute: minute, Uses: 1})
	}

	for i := range 2 {
		uses = append(uses, KeyUse{ApplicationID: app.ID, KeyID: key.ID, Method: "GET", Route: "r", Status: 200,
			Source: "10.0.1." + strconv.Itoa(i), Minute: minute.Add(time.Minute), Uses: 1})
	}

	uses = append(uses, KeyUse{ApplicationID: app.ID, KeyID: key.ID, Method: "GET", Route: "r", Status: 200,
		Source: "10.0.2.0", Minute: minute.Add(2 * time.Minute), Uses: 1},
		KeyUse{ApplicationID: other.ID, KeyID: otherKey.ID, Method: "GET", Route: "r", Status: 200,
			Source: "10.0.3.0", Minute: minute, Uses: 1})

	if _, err := a.RecordKeyUses(t.Context(), uses); err != nil {
		t.Fatal(err)
	}

	paged := func(appID string, since, until time.Time) []AuditRecord {
		var (
			out   []AuditRecord
			after AuditPlace
		)

		for range 100 {
			page, err := a.AuditRange(t.Context(), appID, since, until, after, 2)
			if err != nil {
				t.Fatal(err)
			}

			out = append(out, page...)

			if len(page) < 2 {
				return out
			}

			after = AuditPlace{At: page[len(page)-1].At, ID: page[len(page)-1].ID}
		}

		t.Fatal("the pages never ended")

		return nil
	}

	// A PLACE BEFORE THE RANGE'S START READS FROM THE START, never before it.
	early, err := a.AuditRange(t.Context(), app.ID, minute.Add(time.Minute), minute.Add(3*time.Minute),
		AuditPlace{At: minute.Add(-time.Hour), ID: strings.Repeat("f", 32)}, 100)
	if err != nil || len(early) != 3 || early[0].At.Before(minute.Add(time.Minute)) {
		t.Fatalf("a page placed before its range read %+v, %v; want its range's three", early, err)
	}

	for name, c := range map[string]struct {
		appID        string
		since, until time.Time
		want         int
	}{
		"the application's whole range": {app.ID, minute, minute.Add(3 * time.Minute), 10},
		"from its second minute":        {app.ID, minute.Add(time.Minute), minute.Add(3 * time.Minute), 3},
		"before its second minute":      {app.ID, minute, minute.Add(time.Minute), 7},
		"every application's first":     {"", minute, minute.Add(time.Minute), 8},
		"every application's later":     {"", minute.Add(time.Minute), minute.Add(3 * time.Minute), 3},
		"the other application's":       {other.ID, minute, minute.Add(3 * time.Minute), 1},
		"a range before any":            {app.ID, minute.Add(-time.Hour), minute, 0},
	} {
		got := paged(c.appID, c.since, c.until)

		seen := map[string]bool{}

		for i := range got {
			r := &got[i]

			switch {
			case seen[r.ID]:
				t.Errorf("%s: %s read twice", name, r.ID)
			case r.At.Before(c.since) || !r.At.Before(c.until):
				t.Errorf("%s: %s at %v is outside [%v, %v)", name, r.ID, r.At, c.since, c.until)
			case c.appID != "" && r.ApplicationID != c.appID:
				t.Errorf("%s: %s is another application's", name, r.ID)
			case i > 0 && (r.At.Before(got[i-1].At) || (r.At.Equal(got[i-1].At) && r.ID <= got[i-1].ID)):
				t.Errorf("%s: %s out of order", name, r.ID)
			}

			seen[r.ID] = true
		}

		if len(got) != c.want {
			t.Errorf("%s: read %d records, want %d", name, len(got), c.want)
		}
	}
}

// THE AUDIT IS FORGOTTEN PAST ITS RETENTION, in batches, every record but the ones a
// standing application, a standing key or a standing application's quotas and allowed hosts
// stand on: its registration, the key's making, its latest quotas and its latest allowed
// hosts (#1031). A removed application's records (its latest quotas and hosts among them),
// a revoked key's, an expired key's and an older quotas' or hosts' are forgotten with the
// rest, and what is younger than the cutoff is kept; a cutoff younger than the least
// retention is refused, and forgets nothing.
func TestTheAuditIsForgottenButWhatStandsOnIt(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	a, _ := newBrowserAllocator(t, clock)
	app := newApp(t, a)

	gone, err := a.CreateApplication(t.Context(), NewApplication{Name: "gone",
		Owner:  ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas: appQuotas, Ceilings: appCeilings, By: "operator ops"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	standing, err := a.CreateApplicationKey(t.Context(), keyFor(app, "standing"))
	if err != nil {
		t.Fatal(err)
	}

	revoked, err := a.CreateApplicationKey(t.Context(), keyFor(app, "revoked"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.RevokeApplicationKey(t.Context(), revoked.ID, ApplicationKeyRevoked, "operator ops"); err != nil {
		t.Fatal(err)
	}

	expiring := keyFor(app, "expiring")
	expiring.ExpiresAt = now.Add(30 * 24 * time.Hour)

	if _, err := a.CreateApplicationKey(t.Context(), expiring); err != nil {
		t.Fatal(err)
	}

	for _, n := range []int{2, 3} {
		now = now.Add(time.Minute)
		if _, err := a.SetApplicationQuotas(t.Context(), app.ID, QuotaChange{Contexts: &n}, appCeilings,
			"operator ops"); err != nil {
			t.Fatalf("SetApplicationQuotas: %v", err)
		}

		if _, err := a.SetApplicationQuotas(t.Context(), gone.ID, QuotaChange{Contexts: &n}, appCeilings,
			"operator ops"); err != nil {
			t.Fatalf("SetApplicationQuotas: %v", err)
		}

		for _, id := range []string{app.ID, gone.ID} {
			if _, err := a.SetApplicationAllowedHosts(t.Context(), id, []string{"h" + strconv.Itoa(n) + ".example"},
				"operator ops"); err != nil {
				t.Fatalf("SetApplicationAllowedHosts: %v", err)
			}
		}
	}

	if _, err := a.RemoveApplication(t.Context(), gone.ID, "operator ops"); err != nil {
		t.Fatal(err)
	}

	// MORE THAN A BATCH OF A KEY'S USES.
	uses := make([]KeyUse, 0, auditForgetBatch+7)
	for i := range auditForgetBatch + 7 {
		uses = append(uses, KeyUse{ApplicationID: app.ID, KeyID: standing.ID, Method: "GET", Route: "r",
			Status: 200, Source: "10.1." + strconv.Itoa(i/256) + "." + strconv.Itoa(i%256), Minute: now, Uses: 1})
	}

	if _, err := a.RecordKeyUses(t.Context(), uses); err != nil {
		t.Fatal(err)
	}

	everyone := func() int {
		all, err := a.AuditRange(t.Context(), "", time.Time{}, now.Add(1000*24*time.Hour), AuditPlace{}, 100000)
		if err != nil {
			t.Fatal(err)
		}

		return len(all)
	}

	before := everyone()

	// NOT YET KEPT LONG ENOUGH, two days on, when everything is older than the cutoff.
	now = now.Add(2 * 24 * time.Hour)

	if n, err := a.ForgetAuditBefore(t.Context(), now.Add(-23*time.Hour-59*time.Minute)); err == nil || n != 0 ||
		!strings.Contains(err.Error(), "kept at least 24h0m0s") {
		t.Fatalf("a cutoff 23h59m ago forgot %d, %v", n, err)
	}

	if got := everyone(); got != before {
		t.Fatalf("a refused cutoff left %d of %d records", got, before)
	}

	now = now.Add(100 * 24 * time.Hour)

	// A RECORD YOUNGER THAN THE CUTOFF, kept.
	young := KeyUse{ApplicationID: app.ID, KeyID: standing.ID, Method: "GET", Route: "young", Status: 200,
		Minute: now, Uses: 1}
	if _, err := a.RecordKeyUses(t.Context(), []KeyUse{young}); err != nil {
		t.Fatal(err)
	}

	n, err := a.ForgetAuditBefore(t.Context(), now.Add(-90*24*time.Hour))
	if err != nil {
		t.Fatalf("ForgetAuditBefore: %v", err)
	}

	if after := everyone(); int64(before+1-after) != n || n < auditForgetBatch {
		t.Fatalf("forgot %d, and %d of %d records are left", n, after, before+1)
	}

	kept := map[string]int{}

	left := auditOf(t, a, app.ID)
	for i := range left {
		kept[left[i].Kind+" "+left[i].Subject+" "+left[i].Detail]++
	}

	want := map[string]int{
		application.EventCreated + "  " + mustDetail(t, a, app.ID, application.EventCreated):         1,
		application.EventKeyCreated + " key:" + standing.ID + " " + mustKeyDetail(t, a, standing.ID): 1,
		application.EventQuotasChanged + "  contexts 3, concurrent sessions " +
			strconv.Itoa(appQuotas.ConcurrentSessions) + ", sessions per minute " +
			strconv.Itoa(appQuotas.SessionsPerMinute): 1,
		application.EventAllowedHosts + "  h3.example":    1,
		application.EventKeyUsed + " route:young GET 200": 1,
	}

	if !reflect.DeepEqual(kept, want) {
		t.Fatalf("kept %v; want %v", kept, want)
	}

	if got := auditOf(t, a, gone.ID); len(got) != 0 {
		t.Fatalf("a removed application's records were kept: %+v", got)
	}
}

// mustDetail is the detail of app's one record of kind.
func mustDetail(t *testing.T, a *Allocator, appID, kind string) string {
	t.Helper()

	got := recordsOf(auditOf(t, a, appID), kind)
	if len(got) != 1 {
		t.Fatalf("%d %s records", len(got), kind)
	}

	return got[0].Detail
}

// mustKeyDetail is the detail of the record of key id's making.
func mustKeyDetail(t *testing.T, a *Allocator, id string) string {
	t.Helper()

	k, err := a.ApplicationKey(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}

	made := recordsOf(auditOf(t, a, k.ApplicationID), application.EventKeyCreated)
	for i := range made {
		if made[i].KeyID == id {
			return made[i].Detail
		}
	}

	t.Fatalf("no record of key %s's making", id)

	return ""
}

// WHAT WAS DONE TO AN APPLICATION IS LISTED APART FROM ITS AUDIT: `show` reads its
// registration and its keys, never a key's uses or what its sessions did, which the
// export reads.
func TestAnApplicationsShowLeavesTheAuditOut(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	key, err := a.CreateApplicationKey(t.Context(), keyFor(app, "shown"))
	if err != nil {
		t.Fatal(err)
	}

	startedSession(t, a, app, g)

	if _, err := a.RecordKeyUses(t.Context(), []KeyUse{{ApplicationID: app.ID, KeyID: key.ID, Method: "GET",
		Route: "GET /api/v1/application", Status: 200, Minute: time.Now(), Uses: 1}}); err != nil {
		t.Fatal(err)
	}

	shown, err := a.ApplicationEvents(t.Context(), app.ID, 100)
	if err != nil {
		t.Fatal(err)
	}

	kinds := map[string]bool{}
	for _, e := range shown {
		kinds[e.Kind] = true
	}

	if !kinds[application.EventCreated] || !kinds[application.EventKeyCreated] || len(kinds) != 2 {
		t.Fatalf("show listed %v; want its registration and its key's making alone", kinds)
	}

	if audit := auditOf(t, a, app.ID); len(recordsOf(audit, application.EventKeyUsed)) != 1 ||
		len(recordsOf(audit, application.EventSessionStarted)) != 1 {
		t.Fatalf("the audit holds %+v", audit)
	}
}

// THE KINDS SHOW LEAVES OUT ARE THE AUDIT'S OWN, written in three places: Go's list,
// ListApplicationEvents' NOT IN and the partial index that read is served by, in each
// engine's migration, which a planner takes only where the two read alike; and each kind added
// since migration 125 by a term of the read's own (`kind <> '...'`), which leaves the index alone.
// Each is held to the Go list.
func TestTheKindsShowLeavesOutAreTheAudits(t *testing.T) {
	t.Parallel()

	// sinceIndex are the audit's kinds added after migration 125 made the index.
	sinceIndex := []string{application.EventContextEgressChanged}

	want := slices.Sorted(slices.Values(application.AuditEvents))
	indexed := slices.DeleteFunc(slices.Clone(want), func(k string) bool { return slices.Contains(sinceIndex, k) })

	migration := func(dir string) string {
		b, err := os.ReadFile(filepath.Join("..", "state", dir, "0125_application_audit.sql"))
		if err != nil {
			t.Fatal(err)
		}

		return string(b)
	}

	notIn := func(where, text string) []string {
		_, rest, ok := strings.Cut(text, "kind NOT IN (")
		list, _, closed := strings.Cut(rest, ")")

		if !ok || !closed {
			t.Errorf("%s names no kinds it leaves out", where)

			return nil
		}

		var got []string
		for _, kind := range strings.Split(list, ",") {
			got = append(got, strings.Trim(strings.TrimSpace(kind), "'"))
		}

		slices.Sort(got)

		return got
	}

	query := generatedQueryIn(t, "applications.sql.go", "listApplicationEvents")

	for where, text := range map[string]string{
		"ListApplicationEvents":      query,
		"SQLite's partial index":     migration("migrations"),
		"PostgreSQL's partial index": migration("pgmigrations"),
	} {
		if got := notIn(where, text); !slices.Equal(got, indexed) {
			t.Errorf("%s's NOT IN leaves out %v; want application.AuditEvents but those added since, %v", where,
				got, indexed)
		}
	}

	// EVERY KIND ADDED SINCE, AND ONLY THOSE, by a term of the read's own.
	var terms []string

	for rest := query; ; {
		_, after, ok := strings.Cut(rest, "kind <> '")
		if !ok {
			break
		}

		kind, tail, _ := strings.Cut(after, "'")
		terms, rest = append(terms, kind), tail
	}

	slices.Sort(terms)

	if !slices.Equal(terms, slices.Sorted(slices.Values(sinceIndex))) {
		t.Errorf("ListApplicationEvents leaves out %v by terms of its own; want %v", terms, sinceIndex)
	}
}

// THE AUDIT'S READS SEEK THEIR INDEXES, each step by the constraint that bounds it, which a
// plan alone tells from an index that is decoration: show's past every key's use, each
// export from its exact place, by both columns, to its end, the retention's oldest rows and
// its question of whether a quotas' record is its application's latest, and the embed
// origins' rate over its minute. None scans a table or sorts in a temporary tree. SQLite's
// plans alone: PostgreSQL's planner has its own vocabulary, and its suite runs these reads.
func TestTheAuditsReadsSeekTheirIndexes(t *testing.T) {
	skipOnPostgres(t, "EXPLAIN QUERY PLAN and the SEARCH/USING INDEX vocabulary are SQLite's")

	a, _ := newBrowserAllocator(t, nil)

	for name, steps := range map[string][]string{
		"listApplicationEvents": {"application_events_shown_idx (application_id=?)"},
		"listApplicationAuditOf": {
			"application_events_application_at_idx (application_id=? AND (at,id)>(?,?) AND at<?)"},
		"listApplicationAudit": {"application_events_at_idx ((at,id)>(?,?) AND at<?)"},
		"forgetApplicationAuditBefore": {"SEARCH e USING INDEX application_events_at_idx (at<?)",
			"application_events_kind_idx (application_id=? AND kind=? AND at>?)"},
		"applicationKeyEventsSince": {
			"application_events_application_at_idx (application_id=? AND at>? AND at<?)"},
	} {
		query := generatedQueryIn(t, "applications.sql.go", name)

		args := []any{}
		for i := 1; strings.Contains(query, "$"+strconv.Itoa(i)); i++ {
			args = append(args, "1")
		}

		plan := queryPlanOf(t, a, query, args...)
		lines := strings.Split(strings.TrimSpace(plan), "\n")

		for _, want := range steps {
			if !slices.ContainsFunc(lines, func(step string) bool {
				return strings.HasPrefix(step, "SEARCH ") && strings.Contains(step, want)
			}) {
				t.Errorf("%s does not search %s:\n%s", name, want, plan)
			}
		}

		for _, step := range lines {
			if strings.HasPrefix(step, "SCAN ") || strings.Contains(step, "TEMP B-TREE") {
				t.Errorf("%s walks or sorts (%s):\n%s", name, step, plan)
			}
		}
	}
}

// generatedQueryIn is the SQL sqlc compiled for the constant name in file.
func generatedQueryIn(t *testing.T, file, name string) string {
	t.Helper()

	src, err := os.ReadFile(filepath.Join("..", "state", "ledgerdb", file))
	if err != nil {
		t.Fatalf("read the generated queries: %v", err)
	}

	_, rest, ok := strings.Cut(string(src), "const "+name+" = `")
	body, _, closed := strings.Cut(rest, "`")

	if !ok || !closed {
		t.Fatalf("%s has no constant %s; if the query was renamed, rename it here too", file, name)
	}

	return body
}

// queryPlanOf is SQLite's plan for query with args.
func queryPlanOf(t *testing.T, a *Allocator, query string, args ...any) string {
	t.Helper()

	rows, err := a.db.Reader().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}

	defer func() { _ = rows.Close() }()

	var plan strings.Builder

	for rows.Next() {
		var (
			id, parent, notUsed int
			detail              string
		)

		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan a plan step: %v", err)
		}

		plan.WriteString(detail + "\n")
	}

	if err := rows.Err(); err != nil || plan.Len() == 0 {
		t.Fatalf("read the plan: %v, %q", err, plan.String())
	}

	return plan.String()
}

// A RELEASE AN OPERATOR ASKS IS AUDITED AS THE OPERATOR'S, naming no key; one the browser
// session controller asks of its own (a timeout, a context's deletion) is not, since the
// reason its session's end records is that controller's account.
func TestAReleaseIsAuditedAsWhoeverAskedIt(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	byOperator, _ := startedSession(t, a, app, g)
	byController, _ := startedSession(t, a, app, g)

	if err := a.RequestBrowserRelease(t.Context(), byOperator.ID, browser.ReleaseOperator,
		application.ActorOperator("ops")); err != nil {
		t.Fatalf("RequestBrowserRelease by an operator: %v", err)
	}

	if err := a.RequestBrowserRelease(t.Context(), byController.ID, browser.ReleaseContextDeleted,
		"billet browser session controller"); err != nil {
		t.Fatalf("RequestBrowserRelease by the controller: %v", err)
	}

	asked := recordsOf(auditOf(t, a, app.ID), application.EventSessionReleaseAsked)
	if len(asked) != 1 {
		t.Fatalf("recorded %d releases asked; want the operator's alone: %+v", len(asked), asked)
	}

	if r := asked[0]; r.Subject != application.Subject(application.SubjectSession, byOperator.ID) ||
		application.ActorClass(r.Actor) != application.ActorClassOperator || r.KeyID != "" || r.KeyPrefix != "" ||
		r.Detail != string(browser.ReleaseOperator) || r.Source != "" {
		t.Errorf("the operator's release was recorded %+v", r)
	}
}

// A RECORD NAMES A KEY ITS ACTOR NAMES ONLY AS ITS OWN APPLICATION'S: an action on one
// application's context whose actor's words name another application's key records no
// key, and so no prefix, for the application to read as its own.
func TestARecordNamesNoOtherApplicationsKey(t *testing.T) {
	a, _ := newBrowserAllocator(t, nil)
	app := newApp(t, a)

	other, err := a.CreateApplication(t.Context(), NewApplication{Name: "other",
		Owner:  ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas: appQuotas, Ceilings: appCeilings, By: "operator ops"})
	if err != nil {
		t.Fatal(err)
	}

	otherKey, err := a.CreateApplicationKey(t.Context(), keyFor(other, "other-key"))
	if err != nil {
		t.Fatal(err)
	}

	c := newContext(t, a, app, "user-1")

	if _, err := a.DeleteBrowserContextOf(t.Context(), app.ID, c.ID,
		application.ActorKey(other.ID, otherKey.ID)); err != nil {
		t.Fatalf("DeleteBrowserContextOf: %v", err)
	}

	deleted := recordsOf(auditOf(t, a, app.ID), application.EventContextDeleted)
	if len(deleted) != 1 || deleted[0].KeyID != "" || deleted[0].KeyPrefix != "" {
		t.Fatalf("the deletion was recorded %+v; want no key of another application", deleted)
	}
}
