package alloc

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/application"
)

// AN APPLICATION'S ALLOWED HOSTS ARE AN OPERATOR'S, REPLACED WHOLE AND RECORDED (#1031): kept in
// their one sorted form, read back with the application, each change an event in the
// transaction that made it; a list the parser refuses writes nothing, an unchanged list records
// nothing, and none is no list at all, never a list of nothing.
func TestAnApplicationsAllowedHostsAreReplacedWholeAndRecorded(t *testing.T) {
	a, _ := newBrowserAllocator(t, nil)
	ctx := t.Context()
	app := newApp(t, a)

	if got := mustRead[Application](t)(a.Application(ctx, app.ID)); got.AllowedHosts != nil ||
		got.AllowedHostsUnreadable {
		t.Fatalf("a new application's allowed hosts read %#v (unreadable %v), want no list", got.AllowedHosts,
			got.AllowedHostsUnreadable)
	}

	want := []string{"m.media-amazon.com", "www.amazon.com"}

	set, err := a.SetApplicationAllowedHosts(ctx, app.ID, []string{"WWW.amazon.com", "m.media-amazon.com"},
		"operator ops")
	if err != nil || !slices.Equal(set, want) {
		t.Fatalf("SetApplicationAllowedHosts = %q, %v; want %q", set, err, want)
	}

	if got := mustRead[Application](t)(a.Application(ctx, app.ID)); !slices.Equal(got.AllowedHosts, want) {
		t.Errorf("the application reads %q, want %q", got.AllowedHosts, want)
	}

	events := mustRead[[]ApplicationEvent](t)(a.ApplicationEvents(ctx, app.ID, 1))
	if len(events) != 1 || events[0].Kind != application.EventAllowedHosts ||
		events[0].Detail != "m.media-amazon.com www.amazon.com" || events[0].Actor != "operator ops" {
		t.Fatalf("the change recorded %+v", events)
	}

	// THE SAME LIST AGAIN CHANGES NOTHING, and records nothing.
	if _, err := a.SetApplicationAllowedHosts(ctx, app.ID, want, "operator other"); err != nil {
		t.Fatal(err)
	}

	if got := mustRead[[]ApplicationEvent](t)(a.ApplicationEvents(ctx, app.ID, 1)); got[0].Actor != "operator ops" {
		t.Errorf("an unchanged list recorded %+v", got[0])
	}

	// A REFUSED LIST WRITES NOTHING.
	for _, bad := range [][]string{{"*.amazon.com"}, {"10.0.0.1"}, {}} {
		if _, err := a.SetApplicationAllowedHosts(ctx, app.ID, bad, "operator ops"); !errors.Is(err, ErrAllowedHosts) {
			t.Errorf("%q answered %v, want ErrAllowedHosts", bad, err)
		}
	}

	if got := mustRead[Application](t)(a.Application(ctx, app.ID)); !slices.Equal(got.AllowedHosts, want) {
		t.Errorf("a refused list wrote %q", got.AllowedHosts)
	}

	// NONE IS NO LIST, recorded as none.
	if set, err := a.SetApplicationAllowedHosts(ctx, app.ID, nil, "operator ops"); err != nil || set != nil {
		t.Fatalf("clearing the list answered %q, %v", set, err)
	}

	if got := mustRead[Application](t)(a.Application(ctx, app.ID)); got.AllowedHosts != nil {
		t.Errorf("a cleared list reads %#v, want none", got.AllowedHosts)
	}

	if got := mustRead[[]ApplicationEvent](t)(a.ApplicationEvents(ctx, app.ID, 1)); got[0].Kind !=
		application.EventAllowedHosts || got[0].Detail != "none" {
		t.Errorf("the clearing recorded %+v", got[0])
	}

	// A REMOVED APPLICATION'S LIST IS WRITTEN NO MORE.
	if _, err := a.RemoveApplication(ctx, app.ID, "operator ops"); err != nil {
		t.Fatal(err)
	}

	if _, err := a.SetApplicationAllowedHosts(ctx, app.ID, want, "operator ops"); !errors.Is(err,
		ErrApplicationRemoved) {
		t.Errorf("a removed application's list answered %v, want ErrApplicationRemoved", err)
	}
}

// NO SESSION WITH A LIST IS RECORDED WHILE NO NODE ENFORCES ONE (#1031): a session its
// application's list holds, or one that asks for a list, is refused before anything is
// charged, never placed where it would reach every public destination; one with no list is
// placed as before.
func TestASessionWithAListIsRefusedWhileNoNodeEnforcesOne(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	ctx := t.Context()
	app := newApp(t, a)

	asking := aSessionRequest(app, g)
	asking.AllowedHosts = []string{"www.amazon.com"}

	if _, _, err := a.CreateBrowserSession(ctx, asking); !errors.Is(err, ErrNoCapacity) ||
		!strings.Contains(err.Error(), "allowed hosts") {
		t.Fatalf("a session asking for a list answered %v, want ErrNoCapacity naming allowed hosts", err)
	}

	if _, err := a.SetApplicationAllowedHosts(ctx, app.ID, []string{"www.amazon.com"}, "operator ops"); err != nil {
		t.Fatal(err)
	}

	if _, _, err := a.CreateBrowserSession(ctx, aSessionRequest(app, g)); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a session held to its application's list answered %v, want ErrNoCapacity", err)
	}

	if got, err := a.BrowserSessionsOf(ctx, app.ID, true, 10); err != nil || len(got) != 0 {
		t.Fatalf("a refused session was recorded: %d sessions, %v", len(got), err)
	}

	if _, err := a.SetApplicationAllowedHosts(ctx, app.ID, nil, "operator ops"); err != nil {
		t.Fatal(err)
	}

	s, _, err := a.CreateBrowserSession(ctx, aSessionRequest(app, g))
	if err != nil {
		t.Fatalf("a session with no list answered %v", err)
	}

	if s.AllowedHosts != nil || sessionOf(t, a, s.ID).AllowedHosts != nil {
		t.Errorf("a session with no list was recorded with %q", sessionOf(t, a, s.ID).AllowedHosts)
	}
}

// A SESSION'S LIST STAYS WITHIN ITS APPLICATION'S (#1031): one naming a host its application's
// list does not is refused as a list it may not name, before any placement, and so is an empty
// list, which is never read as none.
func TestASessionsListNeverWidensItsApplications(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	ctx := t.Context()
	app := newApp(t, a)

	if _, err := a.SetApplicationAllowedHosts(ctx, app.ID, []string{"www.amazon.com"}, "operator ops"); err != nil {
		t.Fatal(err)
	}

	for _, asked := range [][]string{{"www.amazon.com", "evil.example"}, {}} {
		req := aSessionRequest(app, g)
		req.AllowedHosts = asked

		if _, _, err := a.CreateBrowserSession(ctx, req); !errors.Is(err, ErrAllowedHosts) {
			t.Errorf("a session asking %q answered %v, want ErrAllowedHosts", asked, err)
		}
	}
}

// A DEPLOYMENT THAT REQUIRES A LIST REFUSES A SESSION WITH NONE (server.browsers.require_allowed_hosts,
// #1031): its application, its context and its request name none between them.
func TestARequiredListRefusesASessionWithNone(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	WithAllowedHostsRequired(true)(a)

	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	_, _, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g))
	if !errors.Is(err, ErrAllowedHosts) || !strings.Contains(err.Error(), "requires a list") {
		t.Fatalf("a session with no list under the requirement answered %v, want ErrAllowedHosts", err)
	}
}

// A CONTEXT'S LIST STAYS WITHIN ITS APPLICATION'S AND IS KEPT WITH IT (#1031), and its sessions
// are held to it: a context naming a host its application's list does not is refused and
// recorded nowhere; one within it is read back with its list, and a session of it is held to it.
func TestAContextsListStaysWithinItsApplicationsAndHoldsItsSessions(t *testing.T) {
	a, _ := newContextAllocator(t, nil)
	ctx := t.Context()
	app := newApp(t, a)

	if _, err := a.SetApplicationAllowedHosts(ctx, app.ID, []string{"m.media-amazon.com", "www.amazon.com"},
		"operator ops"); err != nil {
		t.Fatal(err)
	}

	if _, err := a.CreateBrowserContext(ctx, BrowserContextRequest{ApplicationID: app.ID, ExternalID: "wide",
		Chosen: chosenIdentity, AllowedHosts: []string{"www.amazon.com", "evil.example"}}); !errors.Is(err,
		ErrAllowedHosts) {
		t.Fatalf("a context wider than its application answered %v, want ErrAllowedHosts", err)
	}

	if _, err := a.BrowserContextByExternalID(ctx, app.ID, "wide"); !errors.Is(err, ErrBrowserContextNotFound) {
		t.Fatalf("a refused context was recorded: %v", err)
	}

	c, err := a.CreateBrowserContext(ctx, BrowserContextRequest{ApplicationID: app.ID, ExternalID: "narrow",
		Chosen: chosenIdentity, AllowedHosts: []string{"WWW.amazon.com"}})
	if err != nil {
		t.Fatalf("a context within its application answered %v", err)
	}

	want := []string{"www.amazon.com"}

	if !slices.Equal(c.AllowedHosts, want) {
		t.Errorf("the context was made with %q, want %q", c.AllowedHosts, want)
	}

	if got := mustRead[BrowserContextView](t)(a.BrowserContext(ctx, c.ID)); !slices.Equal(got.Context.AllowedHosts,
		want) {
		t.Errorf("the context reads %q, want %q", got.Context.AllowedHosts, want)
	}

	// ITS SESSION ASKING A HOST ITS APPLICATION'S LIST NAMES BUT ITS OWN DOES NOT IS REFUSED.
	req := BrowserSessionRequest{ApplicationID: app.ID, ContextID: c.ID, ContextEpoch: c.Epoch,
		GoldenID: "0123456789abcdef0123456789abcdef", Asked: chosenIdentity, Learn: true,
		IdleTimeout: 5 * time.Minute, Lifetime: time.Hour, StartWithin: 2 * time.Minute,
		AllowedHosts: []string{"m.media-amazon.com"}}

	if _, _, err := a.CreateBrowserSession(ctx, req); !errors.Is(err, ErrAllowedHosts) {
		t.Errorf("a session wider than its context answered %v, want ErrAllowedHosts", err)
	}
}

// A LIST BILLET DID NOT WRITE ADMITS NOTHING (#1031): an application's is read as unreadable,
// never as no list, and refuses its sessions and its contexts' lists until it is set again; a
// session's row is read as unreadable too, which the controller never starts.
func TestAListBilletDidNotWriteAdmitsNothing(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	ctx := t.Context()
	app := newApp(t, a)

	s, _, err := a.CreateBrowserSession(ctx, aSessionRequest(app, g))
	if err != nil {
		t.Fatal(err)
	}

	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE applications SET allowed_hosts = $1 WHERE application_id = $2`,
			"b.example a.example", app.ID); err != nil {
			return err
		}

		_, err := tx.ExecContext(ctx, `UPDATE browser_sessions SET allowed_hosts = $1 WHERE id = $2`,
			"*.example", s.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	got := mustRead[Application](t)(a.Application(ctx, app.ID))
	if !got.AllowedHostsUnreadable || got.AllowedHosts != nil {
		t.Errorf("an unsorted list reads %q, unreadable %v; want unreadable", got.AllowedHosts,
			got.AllowedHostsUnreadable)
	}

	if _, _, err := a.CreateBrowserSession(ctx, aSessionRequest(app, g)); !errors.Is(err, ErrAllowedHosts) {
		t.Errorf("a session under an unreadable list answered %v, want ErrAllowedHosts", err)
	}

	if read := sessionOf(t, a, s.ID); !read.AllowedHostsUnreadable || read.AllowedHosts != nil {
		t.Errorf("a session's unreadable list reads %q, unreadable %v", read.AllowedHosts, read.AllowedHostsUnreadable)
	}

	// SET AGAIN, IT READS.
	if _, err := a.SetApplicationAllowedHosts(ctx, app.ID, nil, "operator ops"); err != nil {
		t.Fatal(err)
	}

	if got := mustRead[Application](t)(a.Application(ctx, app.ID)); got.AllowedHostsUnreadable {
		t.Error("a list set again still reads unreadable")
	}
}
