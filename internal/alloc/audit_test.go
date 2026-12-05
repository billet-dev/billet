package alloc

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/browser"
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

	for _, r := range records {
		if r.Kind == kind {
			out = append(out, r)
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
	a, epoch := newContextAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)

	key, err := a.CreateApplicationKey(t.Context(), keyFor(app, "auditor", "browser:contexts", "browser:sessions"))
	if err != nil {
		t.Fatalf("CreateApplicationKey: %v", err)
	}

	const source = "203.0.113.7"

	ctx := application.WithSource(t.Context(), source)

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

	// A LIVE VIEW'S TOKEN MINTED, OPENED THREE TIMES IN A MINUTE, AND REVOKED TWICE.
	view, err := a.MintBrowserLiveView(ctx, NewBrowserLiveView{SessionID: second.ID, ApplicationID: app.ID,
		KeyID: key.ID, Mode: browser.ViewInput, Hash: hashOf("view-s3ntinel"), TTL: browser.DefaultViewTTL,
		Contexts: true})
	if err != nil {
		t.Fatalf("MintBrowserLiveView: %v", err)
	}

	for range 3 {
		if err := a.MarkBrowserViewOpened(ctx, app.ID, view.ID, second.ID); err != nil {
			t.Fatalf("MarkBrowserViewOpened: %v", err)
		}
	}

	for range 2 {
		if _, err := a.RevokeBrowserLiveView(ctx, view.ID, app.ID, key.ID, "application"); err != nil {
			t.Fatalf("RevokeBrowserLiveView: %v", err)
		}
	}

	// ANOTHER CONTEXT CREATED AND DELETED.
	gone, err := a.CreateBrowserContext(ctx, BrowserContextRequest{ApplicationID: app.ID, KeyID: key.ID,
		ExternalID: "user-2", Chosen: chosenIdentity})
	if err != nil {
		t.Fatalf("CreateBrowserContext: %v", err)
	}

	if _, err := a.DeleteBrowserContextOf(ctx, app.ID, gone.ID, "application "+app.ID+" key "+key.ID); err != nil {
		t.Fatalf("DeleteBrowserContextOf: %v", err)
	}

	got := auditOf(t, a, app.ID)

	session := func(id string) string { return application.Subject(application.SubjectSession, id) }
	context := func(id string) string { return application.Subject(application.SubjectContext, id) }
	viewed := application.Subject(application.SubjectLiveView, view.ID)

	for _, want := range []struct {
		kind, subject string
		count         int
		// asked says the record is of a request: its key and source; otherwise the
		// controller's, with neither.
		asked bool
		uses  int64
	}{
		{application.EventContextCreated, context(c.ID), 1, true, 1},
		{application.EventContextCreated, context(gone.ID), 1, true, 1},
		{application.EventSessionStarted, session(first.ID), 1, true, 1},
		{application.EventSessionStarted, session(second.ID), 1, true, 1},
		{application.EventContextWritten, context(c.ID), 1, false, 1},
		{application.EventSessionEnded, session(first.ID), 1, false, 1},
		{application.EventContextRead, context(c.ID), 1, true, 1},
		{application.EventLiveViewMinted, viewed, 1, true, 1},
		{application.EventLiveViewOpened, viewed, 1, true, 3},
		{application.EventLiveViewRevoked, viewed, 1, true, 1},
		{application.EventContextDeleted, context(gone.ID), 1, true, 1},
	} {
		var matched []AuditRecord

		for _, r := range recordsOf(got, want.kind) {
			if r.Subject == want.subject {
				matched = append(matched, r)
			}
		}

		if len(matched) != want.count {
			t.Errorf("%s of %s left %d records, want %d", want.kind, want.subject, len(matched), want.count)

			continue
		}

		r := matched[0]

		switch {
		case r.Uses != want.uses:
			t.Errorf("%s of %s counts %d uses, want %d", want.kind, want.subject, r.Uses, want.uses)
		case want.asked && (r.Source != source || (r.KeyID != "" && r.KeyPrefix != key.Prefix)):
			t.Errorf("%s of %s reads %+v; want source %s and key prefix %s", want.kind, want.subject, r, source,
				key.Prefix)
		case !want.asked && (r.Source != "" || r.Actor != application.ActorController):
			t.Errorf("%s of %s reads %+v; want the controller's, with no source", want.kind, want.subject, r)
		}
	}

	// NOTHING OF THE APPLICATION'S USER, ITS TOKEN OR WHAT A SESSION WAS ASKED.
	for _, r := range got {
		rendered := reflect.ValueOf(r)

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

// A KEY'S USES ARE ONE RECORD A MINUTE FOR EACH ROUTE, METHOD, STATUS AND SOURCE, counted
// across writes: a later write of the same minute adds to its count, another status or
// minute is a record of its own, and each names the route by its pattern and the key by
// its listed prefix. More uses than one statement carries are all written.
func TestAKeysUsesAreOneRecordAMinuteForEachTuple(t *testing.T) {
	a, _ := newBrowserAllocator(t, nil)
	app := newApp(t, a)

	key, err := a.CreateApplicationKey(t.Context(), keyFor(app, "user"))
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

	for _, batch := range [][]KeyUse{{use, refused}, {use}, {later}} {
		if err := a.RecordKeyUses(t.Context(), batch); err != nil {
			t.Fatalf("RecordKeyUses: %v", err)
		}
	}

	got := recordsOf(auditOf(t, a, app.ID), application.EventKeyUsed)
	if len(got) != 3 {
		t.Fatalf("recorded %d key uses: %+v", len(got), got)
	}

	byDetail := map[string]AuditRecord{}
	for _, r := range got {
		byDetail[r.Detail+" "+ts(r.At)] = r
	}

	ok := byDetail["GET 200 "+ts(minute)]
	if ok.Uses != 6 || ok.Subject != "route:GET /api/v1/browser/sessions/{id}" || ok.KeyPrefix != key.Prefix ||
		ok.Source != "203.0.113.7" || ok.KeyID != key.ID || !ok.At.Equal(minute) {
		t.Errorf("the minute's answered uses read %+v; want six, by the route's pattern", ok)
	}

	if r := byDetail["GET 404 "+ts(minute)]; r.Uses != 3 {
		t.Errorf("the minute's refused uses read %+v", r)
	}

	if r := byDetail["GET 200 "+ts(minute.Add(time.Minute))]; r.Uses != 3 {
		t.Errorf("the next minute's uses read %+v", r)
	}

	// MORE THAN A STATEMENT CARRIES, each its own source.
	many := make([]KeyUse, 0, keyUsesAStatement+44)
	for i := range keyUsesAStatement + 44 {
		u := use
		u.Minute = minute.Add(2 * time.Hour)
		u.Source = "10.0." + strconv.Itoa(i/256) + "." + strconv.Itoa(i%256)
		many = append(many, u)
	}

	if err := a.RecordKeyUses(t.Context(), many); err != nil {
		t.Fatalf("RecordKeyUses of %d: %v", len(many), err)
	}

	if got := recordsOf(auditOf(t, a, app.ID), application.EventKeyUsed); len(got) != 3+len(many) {
		t.Fatalf("recorded %d key uses, want %d", len(got), 3+len(many))
	}

	// WHAT THE RECORD DOES NOT KEEP IS REFUSED, never cut short.
	for name, edit := range map[string]func(*KeyUse){
		"a route past its width": func(u *KeyUse) { u.Route = strings.Repeat("r", keyUseSubjectWidth) },
		"a route with a newline": func(u *KeyUse) { u.Route = "GET /a\n" },
		"a key that is no id":    func(u *KeyUse) { u.KeyID = "guest said this" },
		"a source with a space":  func(u *KeyUse) { u.Source = "203.0.113.7 x" },
		"no uses":                func(u *KeyUse) { u.Uses = 0 },
		"a status past three":    func(u *KeyUse) { u.Status = 1000 },
	} {
		u := use
		edit(&u)

		if err := a.RecordKeyUses(t.Context(), []KeyUse{u}); err == nil {
			t.Errorf("%s: recorded", name)
		}
	}
}

// THE AUDIT IS FORGOTTEN PAST ITS RETENTION, but never the record a standing application,
// a standing key or a standing application's quotas stand on: its registration, the key's
// making, and its latest quotas. A removed application's, a revoked key's and an older
// quotas' are forgotten with the rest; a cutoff younger than the least retention is
// refused, and forgets nothing.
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

	for _, n := range []int{2, 3} {
		now = now.Add(time.Minute)
		if _, err := a.SetApplicationQuotas(t.Context(), app.ID, QuotaChange{Contexts: &n}, appCeilings,
			"operator ops"); err != nil {
			t.Fatalf("SetApplicationQuotas: %v", err)
		}
	}

	if _, err := a.RemoveApplication(t.Context(), gone.ID, "operator ops"); err != nil {
		t.Fatal(err)
	}

	before := len(auditOf(t, a, app.ID))

	// NOT YET KEPT LONG ENOUGH.
	if n, err := a.ForgetAuditBefore(t.Context(), now.Add(-time.Hour)); err == nil || n != 0 {
		t.Fatalf("a cutoff an hour ago forgot %d, %v", n, err)
	}

	if got := len(auditOf(t, a, app.ID)); got != before {
		t.Fatalf("a refused cutoff left %d of %d records", got, before)
	}

	now = now.Add(100 * 24 * time.Hour)

	if _, err := a.ForgetAuditBefore(t.Context(), now.Add(-90*24*time.Hour)); err != nil {
		t.Fatalf("ForgetAuditBefore: %v", err)
	}

	kept := map[string]int{}

	for _, r := range auditOf(t, a, app.ID) {
		kept[r.Kind+" "+r.Subject+" "+r.Detail]++
	}

	want := map[string]int{
		application.EventCreated + "  " + mustDetail(t, a, app.ID, application.EventCreated):         1,
		application.EventKeyCreated + " key:" + standing.ID + " " + mustKeyDetail(t, a, standing.ID): 1,
		application.EventQuotasChanged + "  contexts 3, concurrent sessions " +
			strconv.Itoa(appQuotas.ConcurrentSessions) + ", sessions per minute " +
			strconv.Itoa(appQuotas.SessionsPerMinute): 1,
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

	for _, r := range recordsOf(auditOf(t, a, k.ApplicationID), application.EventKeyCreated) {
		if r.KeyID == id {
			return r.Detail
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

	if err := a.RecordKeyUses(t.Context(), []KeyUse{{ApplicationID: app.ID, KeyID: key.ID, Method: "GET",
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
