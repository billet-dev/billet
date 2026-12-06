package alloc

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/browser"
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
// application's list holds, or one that asks for a list, is refused as not enforced before
// anything is charged, never placed where it would reach every public destination, and never
// answered as no room; one with no list is placed as before.
func TestASessionWithAListIsRefusedWhileNoNodeEnforcesOne(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	ctx := t.Context()
	app := newApp(t, a)

	asking := aSessionRequest(app, g)
	asking.AllowedHosts = []string{"www.amazon.com"}

	if _, _, err := a.CreateBrowserSession(ctx, asking); !errors.Is(err, ErrAllowedHostsNotEnforced) ||
		errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a session asking for a list answered %v, want ErrAllowedHostsNotEnforced alone", err)
	}

	if _, err := a.SetApplicationAllowedHosts(ctx, app.ID, []string{"www.amazon.com"}, "operator ops"); err != nil {
		t.Fatal(err)
	}

	if _, _, err := a.CreateBrowserSession(ctx, aSessionRequest(app, g)); !errors.Is(err,
		ErrAllowedHostsNotEnforced) {
		t.Fatalf("a session held to its application's list answered %v, want ErrAllowedHostsNotEnforced", err)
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

	if read := sessionOf(t, a, s.ID); s.AllowedHosts != nil || read.AllowedHosts != nil || read.AllowedHostsUnreadable {
		t.Errorf("a session with no list was recorded with %q (unreadable %v)", read.AllowedHosts,
			read.AllowedHostsUnreadable)
	}

	// JUDGED BEFORE THE QUOTAS: an application at its concurrent sessions is still told its list
	// is not enforced, never told to wait for a quota that would only refuse it again.
	one := 1
	if _, err := a.SetApplicationQuotas(ctx, app.ID, QuotaChange{ConcurrentSessions: &one}, appCeilings,
		"operator ops"); err != nil {
		t.Fatal(err)
	}

	if _, _, err := a.CreateBrowserSession(ctx, aSessionRequest(app, g)); err == nil {
		t.Fatal("a second session past a quota of one was admitted; the quota does not hold here")
	}

	if _, _, err := a.CreateBrowserSession(ctx, asking); !errors.Is(err, ErrAllowedHostsNotEnforced) {
		t.Errorf("a session asking for a list at its quota answered %v, want ErrAllowedHostsNotEnforced", err)
	}
}

// A SESSION'S LIST STAYS WITHIN ITS APPLICATION'S (#1031): one naming a host its application's
// list does not is refused as one that widens it, before any placement; an empty list is
// refused as one naming nothing, never read as none; and one the grammar refuses is refused
// before anything is read.
func TestASessionsListNeverWidensItsApplications(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	ctx := t.Context()
	app := newApp(t, a)

	if _, err := a.SetApplicationAllowedHosts(ctx, app.ID, []string{"www.amazon.com"}, "operator ops"); err != nil {
		t.Fatal(err)
	}

	for asked, want := range map[string]error{
		"www.amazon.com evil.example": application.ErrHostsWiden,
		"":                            application.ErrNoHostListed,
	} {
		req := aSessionRequest(app, g)
		req.AllowedHosts = strings.Fields(asked)

		if req.AllowedHosts == nil {
			req.AllowedHosts = []string{}
		}

		if _, _, err := a.CreateBrowserSession(ctx, req); !errors.Is(err, ErrAllowedHosts) || !errors.Is(err, want) {
			t.Errorf("a session asking %q answered %v, want ErrAllowedHosts wrapping %v", asked, err, want)
		}
	}

	// THE GRAMMAR FIRST: a golden that does not exist would answer otherwise.
	bad := aSessionRequest(app, g)
	bad.GoldenID, bad.AllowedHosts = "ffffffffffffffffffffffffffffffff", []string{"*.amazon.com"}

	if _, _, err := a.CreateBrowserSession(ctx, bad); !errors.Is(err, ErrAllowedHosts) {
		t.Errorf("a wildcard asked of a golden that does not exist answered %v, want ErrAllowedHosts", err)
	}
}

// A DEPLOYMENT THAT REQUIRES A LIST REFUSES A SESSION WITH NONE (server.browsers.require_allowed_hosts,
// #1031): its application, its context and its request name none between them. While no node
// enforces a list, naming one would only be refused too, so the requirement's refusal is that
// one, never the request's fault; a session with a list is refused as not enforced.
func TestARequiredListRefusesASessionWithNone(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	WithAllowedHostsRequired(true)(a)

	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	_, _, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g))
	if !errors.Is(err, ErrAllowedHostsRequired) || errors.Is(err, ErrAllowedHosts) ||
		!strings.Contains(err.Error(), "requires a list") {
		t.Fatalf("a session with no list under the requirement answered %v, want ErrAllowedHostsNotEnforced "+
			"naming the requirement", err)
	}

	listed := aSessionRequest(app, g)
	listed.AllowedHosts = []string{"www.amazon.com"}

	if _, _, err := a.CreateBrowserSession(t.Context(), listed); !errors.Is(err, ErrAllowedHostsNotEnforced) ||
		errors.Is(err, ErrAllowedHostsRequired) {
		t.Fatalf("a session with a list under the requirement answered %v, want ErrAllowedHostsNotEnforced, never "+
			"the requirement's", err)
	}
}

// A CONTEXT'S LIST STAYS WITHIN ITS APPLICATION'S AND IS KEPT WITH IT (#1031), and its sessions
// are held to it: a context naming a host its application's list does not is refused and
// recorded nowhere; one within it is read back with its list; a session of it asking a host
// its own list does not name is refused as wider; and one asking none is held to it.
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
		application.ErrHostsWiden) {
		t.Fatalf("a context wider than its application answered %v, want ErrHostsWiden", err)
	}

	if _, err := a.CreateBrowserContext(ctx, BrowserContextRequest{ApplicationID: app.ID, ExternalID: "empty",
		Chosen: chosenIdentity, AllowedHosts: []string{}}); !errors.Is(err, application.ErrNoHostListed) {
		t.Fatalf("a context asking for a list of nothing answered %v, want ErrNoHostListed", err)
	}

	for _, external := range []string{"wide", "empty"} {
		if _, err := a.BrowserContextByExternalID(ctx, app.ID, external); !errors.Is(err, ErrBrowserContextNotFound) {
			t.Fatalf("a refused context %s was recorded: %v", external, err)
		}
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
		want) || got.Context.AllowedHostsUnreadable {
		t.Errorf("the context reads %q (unreadable %v), want %q", got.Context.AllowedHosts,
			got.Context.AllowedHostsUnreadable, want)
	}

	req := hostsSessionRequest(app, c)
	req.AllowedHosts = []string{"m.media-amazon.com"}

	if _, _, err := a.CreateBrowserSession(ctx, req); !errors.Is(err, application.ErrHostsWiden) {
		t.Errorf("a session wider than its context answered %v, want ErrHostsWiden", err)
	}

	// THE CONTEXT'S LIST ALONE HOLDS A SESSION ASKING NONE, under an application with no list.
	if _, err := a.SetApplicationAllowedHosts(ctx, app.ID, nil, "operator ops"); err != nil {
		t.Fatal(err)
	}

	if _, _, err := a.CreateBrowserSession(ctx, hostsSessionRequest(app, c)); !errors.Is(err,
		ErrAllowedHostsNotEnforced) {
		t.Errorf("a session of a context with a list answered %v, want ErrAllowedHostsNotEnforced", err)
	}
}

// A LISTED SESSION OF A CONTEXT WHOSE WRITER IS HELD IS TOLD ITS LIST IS NOT ENFORCED (#1031),
// never told the context is locked: the list is judged before the context's writer, and no wait
// for the writer changes it.
func TestAListedSessionIsJudgedBeforeItsContextsWriter(t *testing.T) {
	a, epoch := newContextAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	ctx := t.Context()
	app := newApp(t, a)

	c, err := a.CreateBrowserContext(ctx, BrowserContextRequest{ApplicationID: app.ID, ExternalID: "held",
		Chosen: chosenIdentity})
	if err != nil {
		t.Fatal(err)
	}

	writer := hostsSessionRequest(app, c)
	writer.GoldenID, writer.Persist, writer.SaveTimeout = g.ID, true, time.Minute

	if _, _, err := a.CreateBrowserSession(ctx, writer); err != nil {
		t.Fatalf("the context's writer answered %v", err)
	}

	again := writer
	if _, _, err := a.CreateBrowserSession(ctx, again); !errors.Is(err, ErrContextLocked) {
		t.Fatalf("a second persisting session answered %v; the writer does not hold here", err)
	}

	again.AllowedHosts = []string{"www.amazon.com"}

	if _, _, err := a.CreateBrowserSession(ctx, again); !errors.Is(err, ErrAllowedHostsNotEnforced) ||
		errors.Is(err, ErrContextLocked) {
		t.Errorf("a listed session under a held writer answered %v, want ErrAllowedHostsNotEnforced", err)
	}

	if err := a.JudgeSessionAllowedHosts(ctx, again); !errors.Is(err, ErrAllowedHostsNotEnforced) {
		t.Errorf("the read's judgement answered %v, want ErrAllowedHostsNotEnforced", err)
	}

	if err := a.JudgeSessionAllowedHosts(ctx, writer); err != nil {
		t.Errorf("the read's judgement of a session with no list answered %v", err)
	}
}

// AN APPLICATION'S LIST NARROWED AFTER ITS CONTEXT WAS MADE HOLDS THE CONTEXT'S SESSIONS
// (#1031): one asking none is held to the hosts both lists name, and two lists naming nothing
// in common refuse it as a conflict of the lists, never as the request's fault.
func TestAListNarrowedLaterHoldsAnOlderContextsSessions(t *testing.T) {
	a, _ := newContextAllocator(t, nil)
	ctx := t.Context()
	app := newApp(t, a)

	c, err := a.CreateBrowserContext(ctx, BrowserContextRequest{ApplicationID: app.ID, ExternalID: "older",
		Chosen: chosenIdentity, AllowedHosts: []string{"www.amazon.com"}})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.SetApplicationAllowedHosts(ctx, app.ID, []string{"m.media-amazon.com"}, "operator ops"); err != nil {
		t.Fatal(err)
	}

	if _, _, err := a.CreateBrowserSession(ctx, hostsSessionRequest(app, c)); !errors.Is(err,
		ErrAllowedHostsConflict) || errors.Is(err, ErrAllowedHosts) {
		t.Errorf("a session under two lists naming nothing in common answered %v, want ErrAllowedHostsConflict alone",
			err)
	}
}

// A LIST BILLET DID NOT WRITE ADMITS NOTHING (#1031): an application's is read as unreadable,
// never as no list, and refuses its sessions and any context naming a list of its own until it
// is set again, while a context naming none is still made; a context's unreadable list refuses
// its sessions; and a session's row is read as unreadable, which the controller never starts.
// Each refusal is the ledger's could-not-tell, never the request's fault.
func TestAListBilletDidNotWriteAdmitsNothing(t *testing.T) {
	a, epoch := newContextAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	ctx := t.Context()
	app := newApp(t, a)

	s, _, err := a.CreateBrowserSession(ctx, aSessionRequest(app, g))
	if err != nil {
		t.Fatal(err)
	}

	c, err := a.CreateBrowserContext(ctx, BrowserContextRequest{ApplicationID: app.ID, ExternalID: "before",
		Chosen: chosenIdentity})
	if err != nil {
		t.Fatal(err)
	}

	tamper(t, a, `UPDATE applications SET allowed_hosts = $1 WHERE application_id = $2`, "b.example a.example", app.ID)
	tamper(t, a, `UPDATE browser_sessions SET allowed_hosts = $1 WHERE id = $2`, "*.example", s.ID)

	got := mustRead[Application](t)(a.Application(ctx, app.ID))
	if !got.AllowedHostsUnreadable || got.AllowedHosts != nil {
		t.Errorf("an unsorted list reads %q, unreadable %v; want unreadable", got.AllowedHosts,
			got.AllowedHostsUnreadable)
	}

	if _, _, err := a.CreateBrowserSession(ctx, aSessionRequest(app, g)); !errors.Is(err,
		ErrAllowedHostsUnreadable) || errors.Is(err, ErrAllowedHosts) {
		t.Errorf("a session under an unreadable list answered %v, want ErrAllowedHostsUnreadable alone", err)
	}

	if _, err := a.CreateBrowserContext(ctx, BrowserContextRequest{ApplicationID: app.ID, ExternalID: "listed",
		Chosen: chosenIdentity, AllowedHosts: []string{"a.example"}}); !errors.Is(err, ErrAllowedHostsUnreadable) {
		t.Errorf("a context with a list under an unreadable one answered %v, want ErrAllowedHostsUnreadable", err)
	}

	if _, err := a.CreateBrowserContext(ctx, BrowserContextRequest{ApplicationID: app.ID, ExternalID: "unlisted",
		Chosen: chosenIdentity}); err != nil {
		t.Errorf("a context with no list under an unreadable one answered %v, want it made", err)
	}

	if read := sessionOf(t, a, s.ID); !read.AllowedHostsUnreadable || read.AllowedHosts != nil {
		t.Errorf("a session's unreadable list reads %q, unreadable %v", read.AllowedHosts, read.AllowedHostsUnreadable)
	}

	// SET AGAIN, THE APPLICATION'S READS; A CONTEXT'S UNREADABLE LIST STILL REFUSES ITS SESSIONS.
	if _, err := a.SetApplicationAllowedHosts(ctx, app.ID, nil, "operator ops"); err != nil {
		t.Fatal(err)
	}

	if got := mustRead[Application](t)(a.Application(ctx, app.ID)); got.AllowedHostsUnreadable {
		t.Error("a list set again still reads unreadable")
	}

	tamper(t, a, `UPDATE browser_contexts SET allowed_hosts = $1 WHERE id = $2`, "A.example", c.ID)

	if read := mustRead[BrowserContextView](t)(a.BrowserContext(ctx, c.ID)); !read.Context.AllowedHostsUnreadable ||
		read.Context.AllowedHosts != nil {
		t.Errorf("a context's unreadable list reads %q, unreadable %v", read.Context.AllowedHosts,
			read.Context.AllowedHostsUnreadable)
	}

	if _, _, err := a.CreateBrowserSession(ctx, hostsSessionRequest(app, c)); !errors.Is(err,
		ErrAllowedHostsUnreadable) {
		t.Errorf("a session of a context with an unreadable list answered %v, want ErrAllowedHostsUnreadable", err)
	}
}

// hostsSessionRequest asks for a session of c, at the epoch it was read at, from a golden id
// the hosts are judged before.
func hostsSessionRequest(app Application, c browser.Context) BrowserSessionRequest {
	return BrowserSessionRequest{ApplicationID: app.ID, ContextID: c.ID, ContextEpoch: c.Epoch,
		GoldenID: "0123456789abcdef0123456789abcdef", Asked: chosenIdentity, Learn: true,
		IdleTimeout: 5 * time.Minute, Lifetime: time.Hour, StartWithin: 2 * time.Minute}
}

// tamper writes what billet would not, in one transaction, and fails unless it wrote one row.
func tamper(t *testing.T, a *Allocator, stmt string, args ...any) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		res, err := tx.ExecContext(t.Context(), stmt, args...)
		if err != nil {
			return err
		}

		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return fmt.Errorf("wrote %d rows: %w", n, err)
		}

		return nil
	}); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}
