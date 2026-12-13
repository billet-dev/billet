package alloc

import (
	"database/sql"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

// hostsClock is a clock a test moves.
type hostsClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *hostsClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *hostsClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = c.now.Add(d)
}

// recordingAllocator is a browser allocator on a moved clock with its host at wire, a published
// golden and an application.
func recordingAllocator(t *testing.T, wire int) (*Allocator, *hostsClock, Application, BrowserSessionRequest) {
	t.Helper()

	clock := &hostsClock{now: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	a, epoch := newBrowserAllocator(t, clock.Now)
	g := publishedBrowserGolden(t, a, epoch)
	registerBrowserHostAt(t, a, wire, 8)

	app := newApp(t, a)

	return a, clock, app, aSessionRequest(app, g)
}

// A SESSION RECORDS ITS HOSTS ONLY INSIDE ITS APPLICATION'S WINDOW, decided where it is recorded
// (#1587): a window from now to at most a day ahead, audited; a session made outside it makes no
// record, one made inside it does, and a window closed or past records no later session, while
// one already recording keeps its record.
func TestASessionRecordsItsHostsOnlyInsideItsApplicationsWindow(t *testing.T) {
	t.Parallel()

	a, clock, app, req := recordingAllocator(t, RecordHostsWireVersion)
	ctx := t.Context()

	for _, until := range []time.Time{clock.Now(), clock.Now().Add(-time.Minute),
		clock.Now().Add(MaxHostRecording + time.Second)} {
		if err := a.SetHostRecording(ctx, app.ID, until, "operator ops"); !errors.Is(err, ErrHostRecording) {
			t.Errorf("a window to %s from %s answered %v, want ErrHostRecording", until, clock.Now(), err)
		}
	}

	before, _, err := a.CreateBrowserSession(ctx, req)
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	if _, ok, err := a.SessionHostRecordOf(ctx, before.ID); err != nil || ok {
		t.Errorf("a session made with no window has a record: %t, %v", ok, err)
	}

	if err := a.SetHostRecording(ctx, app.ID, clock.Now().Add(2*time.Hour), "operator ops"); err != nil {
		t.Fatalf("SetHostRecording: %v", err)
	}

	if w, ok, err := a.HostRecordingOf(ctx, app.ID); err != nil || !ok || !w.Until.Equal(clock.Now().Add(2*time.Hour)) ||
		w.By != "operator ops" {
		t.Errorf("the window read %+v, %t, %v", w, ok, err)
	}

	if !auditNames(t, a, app.ID, "record_hosts", "until 2026-12-13T14:00:00.000000000Z") {
		t.Error("the window's opening is not in the application's audit")
	}

	inside, _, err := a.CreateBrowserSession(ctx, req)
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	rec, ok, err := a.SessionHostRecordOf(ctx, inside.ID)
	if err != nil || !ok || rec.State != HostsToRead || rec.ApplicationID != app.ID {
		t.Fatalf("a session made inside the window has record %+v, %t, %v; want one to read", rec, ok, err)
	}

	if cleared, err := a.ClearHostRecording(ctx, app.ID, "operator ops"); err != nil || !cleared {
		t.Fatalf("ClearHostRecording: %t, %v", cleared, err)
	}

	if cleared, err := a.ClearHostRecording(ctx, app.ID, "operator ops"); err != nil || cleared {
		t.Errorf("closing no window answered %t, %v; want false", cleared, err)
	}

	if !auditNames(t, a, app.ID, "record_hosts", "off") {
		t.Error("the window's closing is not in the application's audit")
	}

	after, _, err := a.CreateBrowserSession(ctx, req)
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	if _, ok, err := a.SessionHostRecordOf(ctx, after.ID); err != nil || ok {
		t.Errorf("a session made after the window closed has a record: %t, %v", ok, err)
	}

	if _, ok, err := a.SessionHostRecordOf(ctx, inside.ID); err != nil || !ok {
		t.Errorf("closing the window took a recording session's record: %t, %v", ok, err)
	}

	// A WINDOW THAT HAS PASSED records no session either.
	if err := a.SetHostRecording(ctx, app.ID, clock.Now().Add(time.Hour), "operator ops"); err != nil {
		t.Fatalf("SetHostRecording: %v", err)
	}

	clock.Advance(time.Hour)

	endedSession(t, a, before)

	past, _, err := a.CreateBrowserSession(ctx, req)
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	if _, ok, err := a.SessionHostRecordOf(ctx, past.ID); err != nil || ok {
		t.Errorf("a session made at its window's end has a record: %t, %v", ok, err)
	}
}

// A RECORDING SESSION PLACED ON A NODE TOO OLD TO RECORD IS PLACED ALL THE SAME, its record
// settled at once as the node's age (#1587): recording never holds a session off a host.
func TestARecordingSessionOnAnOlderNodeIsSettledUnrecorded(t *testing.T) {
	t.Parallel()

	a, clock, app, req := recordingAllocator(t, RecordHostsWireVersion-1)
	ctx := t.Context()

	if err := a.SetHostRecording(ctx, app.ID, clock.Now().Add(time.Hour), "operator ops"); err != nil {
		t.Fatalf("SetHostRecording: %v", err)
	}

	s, _, err := a.CreateBrowserSession(ctx, req)
	if err != nil {
		t.Fatalf("a recording session on a node at wire %d answered %v", RecordHostsWireVersion-1, err)
	}

	rec, ok, err := a.SessionHostRecordOf(ctx, s.ID)
	if err != nil || !ok || rec.State != HostsNotRecord || rec.Reason != HostsNodeTooOld {
		t.Fatalf("its record is %+v, %t, %v; want unrecorded, %s", rec, ok, err, HostsNodeTooOld)
	}

	if asked, err := a.AskSessionHosts(ctx, s.ID); err != nil || asked {
		t.Errorf("a settled record was marked asked: %t, %v", asked, err)
	}
}

// A SESSION'S BROWSER IS ASKED ONCE AND ITS RECORD SETTLED ONCE, holding only hostnames (#1587):
// the mark is taken once; a host the allowed-host grammar does not admit exactly as given is
// counted as its requests naming no hostname and never kept, a host named twice is kept once;
// a second settlement changes nothing; and a reason outside the closed set settles it unread.
func TestASessionsRecordIsSettledOnceWithHostnamesAlone(t *testing.T) {
	t.Parallel()

	a, clock, app, req := recordingAllocator(t, RecordHostsWireVersion)
	ctx := t.Context()

	if err := a.SetHostRecording(ctx, app.ID, clock.Now().Add(time.Hour), "operator ops"); err != nil {
		t.Fatalf("SetHostRecording: %v", err)
	}

	s, _, err := a.CreateBrowserSession(ctx, req)
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	if asked, err := a.AskSessionHosts(ctx, s.ID); err != nil || !asked {
		t.Fatalf("AskSessionHosts: %t, %v", asked, err)
	}

	if asked, err := a.AskSessionHosts(ctx, s.ID); err != nil || asked {
		t.Errorf("a record asked already was marked again: %t, %v", asked, err)
	}

	if err := a.SettleSessionHosts(ctx, s.ID, SessionHostsRead{NotHostnames: 1, Dropped: 2, Hosts: []SessionHost{
		{Host: "www.example.com", Requests: 3, Answered: true},
		{Host: "10.0.0.1", Requests: 2},
		{Host: "WWW.EXAMPLE.ORG", Requests: 4},
		{Host: "localhost", Requests: 5},
		{Host: "static.example.com", Requests: 1},
		{Host: "www.example.com", Requests: 9},
	}}); err != nil {
		t.Fatalf("SettleSessionHosts: %v", err)
	}

	if err := a.SettleSessionHosts(ctx, s.ID, SessionHostsRead{Hosts: []SessionHost{
		{Host: "other.example.net", Requests: 1}}}); err != nil {
		t.Fatalf("a second settlement: %v", err)
	}

	recs, err := a.SessionHostRecordsOf(ctx, app.ID, 10)
	if err != nil || len(recs) != 1 {
		t.Fatalf("SessionHostRecordsOf: %d records, %v", len(recs), err)
	}

	want := []SessionHost{{Host: "static.example.com", Requests: 1}, {Host: "www.example.com", Requests: 3,
		Answered: true}}
	if r := recs[0]; r.State != HostsRecorded || r.Reason != "" || r.NotHostnames != 1+2+4+5 || r.Dropped != 2 ||
		!slices.Equal(r.Hosts, want) || r.ReadAt.IsZero() {
		t.Errorf("the record is %+v; want recorded with %v, 12 requests naming no hostname and 2 dropped", r, want)
	}

	other, _, err := a.CreateBrowserSession(ctx, req)
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	if err := a.SettleSessionHosts(ctx, other.ID, SessionHostsRead{Unrecorded: "whatever the guest said"}); err != nil {
		t.Fatalf("SettleSessionHosts: %v", err)
	}

	if rec, _, err := a.SessionHostRecordOf(ctx, other.ID); err != nil || rec.State != HostsNotRecord ||
		rec.Reason != HostsUnread {
		t.Errorf("a reason outside the set settled %+v, %v; want unrecorded, %s", rec, err, HostsUnread)
	}
}

// A SESSION'S RECORD IS KEPT SEVEN DAYS AFTER ITS SESSION ENDS, AND THEN FORGOTTEN WHOLE
// (#1587): nothing younger may be asked to be forgotten, a running session's record is kept
// however old, and one whose session ended more than seven days ago goes with its hosts.
func TestASessionsHostsAreForgottenSevenDaysAfterItEnds(t *testing.T) {
	t.Parallel()

	a, clock, app, req := recordingAllocator(t, RecordHostsWireVersion)
	ctx := t.Context()

	if err := a.SetHostRecording(ctx, app.ID, clock.Now().Add(time.Hour), "operator ops"); err != nil {
		t.Fatalf("SetHostRecording: %v", err)
	}

	ended, _, err := a.CreateBrowserSession(ctx, req)
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	running, _, err := a.CreateBrowserSession(ctx, req)
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	for _, id := range []string{ended.ID, running.ID} {
		if err := a.SettleSessionHosts(ctx, id, SessionHostsRead{Hosts: []SessionHost{
			{Host: "www.example.com", Requests: 1}}}); err != nil {
			t.Fatalf("SettleSessionHosts: %v", err)
		}
	}

	endedSession(t, a, ended)

	if _, err := a.ForgetSessionHostsBefore(ctx, clock.Now()); err == nil {
		t.Error("forgetting what a session ended a moment ago was allowed")
	}

	clock.Advance(SessionHostsKept - time.Minute)

	if n, err := a.ForgetSessionHostsBefore(ctx, clock.Now().Add(-SessionHostsKept)); err != nil || n != 0 {
		t.Errorf("a minute short of the week forgot %d, %v", n, err)
	}

	clock.Advance(2 * time.Minute)

	if n, err := a.ForgetSessionHostsBefore(ctx, clock.Now().Add(-SessionHostsKept)); err != nil || n != 2 {
		t.Errorf("past the week forgot %d rows, %v; want the ended session's host and its record", n, err)
	}

	if _, ok, err := a.SessionHostRecordOf(ctx, ended.ID); err != nil || ok {
		t.Errorf("the ended session's record outlived its week: %t, %v", ok, err)
	}

	if recs, err := a.SessionHostRecordsOf(ctx, app.ID, 10); err != nil || len(recs) != 1 ||
		recs[0].SessionID != running.ID || len(recs[0].Hosts) != 1 {
		t.Errorf("the running session's record is %+v, %v; want it kept whole", recs, err)
	}
}

// auditNames says whether app's audit holds a record of kind with detail.
func auditNames(t *testing.T, a *Allocator, app, kind, detail string) bool {
	t.Helper()

	var n int

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM application_events
			WHERE application_id = ? AND kind = ? AND detail = ?`, app, kind, detail).Scan(&n)
	}); err != nil {
		t.Fatalf("read the audit: %v", err)
	}

	return n > 0
}
