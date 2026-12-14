package alloc

import (
	"database/sql"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// measuredVersion saves a new READY version of context id, as f.newVersion does, from a session
// whose egress was measured at addr: the context's last address.
func (f keepAliveFixture) measuredVersion(t *testing.T, id string, addr netip.Addr) browser.Session {
	t.Helper()

	dk := f.ring(id)
	s := runningContextSession(t, f.a, contextSessionRequest(t, f.a, f.app, f.g, id, true))
	measure(t, f.a, s.ID, addr)

	if err := f.a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("RequestBrowserRelease: %v", err)
	}

	versionID, err := newLeaseID()
	if err != nil {
		t.Fatal(err)
	}

	v, err := f.a.BeginContextSave(t.Context(), ContextSave{SessionID: s.ID, VersionID: versionID,
		ObjectKey: "objects/" + versionID, Store: testStore, DataKeyID: dk.ID, SaveBy: f.clock.Now().Add(10 * time.Minute)})
	if err != nil {
		t.Fatalf("BeginContextSave: %v", err)
	}

	if err := f.a.RecordContextSaved(t.Context(), v.ID, 4096, aDigest); err != nil {
		t.Fatalf("RecordContextSaved: %v", err)
	}

	if err := f.a.MarkContextVersionReady(t.Context(), v.ID, 8192, dk.ID); err != nil {
		t.Fatalf("MarkContextVersionReady: %v", err)
	}

	endedSession(t, f.a, s)

	return s
}

// measure makes session's probe and, for a valid addr, records it as the edge would.
func measure(t *testing.T, a *Allocator, session string, addr netip.Addr) {
	t.Helper()

	probe, err := a.SessionEgressProbe(t.Context(), session)
	if err != nil {
		t.Fatalf("SessionEgressProbe: %v", err)
	}

	if !addr.IsValid() {
		return
	}

	if err := a.RecordSessionEgress(t.Context(), probe, addr); err != nil {
		t.Fatalf("RecordSessionEgress: %v", err)
	}
}

// contextRunsOf is every one of context id's runs, a page of limit at a time, newest first, and how
// many pages they took.
func contextRunsOf(t *testing.T, a *Allocator, app, id string, limit int) ([]browser.ContextRun, int) {
	t.Helper()

	var (
		out   []browser.ContextRun
		place ContextRunPlace
		pages int
	)

	for {
		page, next, err := a.ContextRuns(t.Context(), app, id, place, limit)
		if err != nil {
			t.Fatalf("ContextRuns: %v", err)
		}

		out = append(out, page...)
		pages++

		if next == nil {
			return out, pages
		}

		if pages > 10 {
			t.Fatal("the runs' pages never ended")
		}

		place = *next
	}
}

// A CONTEXT'S RUNS ARE THE SESSIONS STARTED FROM IT, EACH WITH WHAT IS KNOWN OF ITS ADDRESS AND
// ITS SIGN-IN, EACH UNKNOWN SAID APART (#1565): a run measured, one probed and unrecorded, one
// never probed; a keep-alive's run pending, then answered, though it saved nothing; a person's
// run never probed, a session that persists nothing among them; newest first, paged, and another
// application's none.
func TestAContextsRunsSayWhatIsKnownOfEach(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixture(t)
	ctx := t.Context()
	saver := netip.MustParseAddr("8.8.8.8")
	kept := netip.MustParseAddr("9.9.9.9")

	c := newContext(t, f.a, f.app, "runs")
	saved := f.measuredVersion(t, c.ID, saver)
	f.clock.advance(time.Minute)

	// A KEEP-ALIVE'S RUN, MEASURED, ITS PROBE NOT YET ANSWERED.
	k := f.set(t, contextOf(t, f.a, c.ID).Context)

	alive, run, err := f.a.FireKeepAlive(ctx, f.fireOf(t, k, time.Hour, 10))
	if err != nil {
		t.Fatalf("FireKeepAlive: %v", err)
	}

	measure(t, f.a, alive.ID, kept)

	runs, _ := contextRunsOf(t, f.a, f.app.ID, c.ID, MaxContextRuns)
	if len(runs) != 2 || runs[0].SessionID != alive.ID || runs[0].SignIn != browser.RunSignInPending ||
		!runs[0].KeepAlive || runs[0].Egress != browser.EgressMeasured || runs[0].Address != kept.String() {
		t.Fatalf("with its probe in flight the runs read %+v", runs)
	}

	if _, err := f.a.RecordKeepAliveProbe(ctx, run.ID, browser.SignInUnknown, browser.RunNotLoaded); err != nil {
		t.Fatalf("RecordKeepAliveProbe: %v", err)
	}

	endedSession(t, f.a, sessionOf(t, f.a, alive.ID))
	f.clock.advance(time.Minute)

	// A PERSON'S RUN, PROBED AND UNRECORDED; then one never probed; and one that persists nothing.
	probed := runningContextSession(t, f.a, contextSessionRequest(t, f.a, f.app, f.g, c.ID, true))
	measure(t, f.a, probed.ID, netip.Addr{})
	endedSession(t, f.a, probed)
	f.clock.advance(time.Minute)

	unprobed := runningContextSession(t, f.a, contextSessionRequest(t, f.a, f.app, f.g, c.ID, true))
	f.clock.advance(time.Minute)

	reader := runningContextSession(t, f.a, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	measure(t, f.a, reader.ID, kept)

	runs, pages := contextRunsOf(t, f.a, f.app.ID, c.ID, 1)
	if pages != 5 || len(runs) != 5 {
		t.Fatalf("a page of one read %d runs in %d pages: %+v", len(runs), pages, runs)
	}

	want := []struct {
		id     string
		egress browser.EgressState
		addr   string
		signIn browser.RunSignIn
		reason browser.RunReason
		alive  bool
	}{
		{reader.ID, browser.EgressMeasured, kept.String(), browser.RunSignInNotProbed, "", false},
		{unprobed.ID, browser.EgressNotProbed, "", browser.RunSignInNotProbed, "", false},
		{probed.ID, browser.EgressUnmeasured, "", browser.RunSignInNotProbed, "", false},
		{alive.ID, browser.EgressMeasured, kept.String(), browser.RunUnknown, browser.RunNotLoaded, true},
		{saved.ID, browser.EgressMeasured, saver.String(), browser.RunSignInNotProbed, "", false},
	}

	for i, w := range want {
		got := runs[i]
		if got.SessionID != w.id || got.Egress != w.egress || got.Address != w.addr || got.SignIn != w.signIn ||
			got.SignInReason != w.reason || got.KeepAlive != w.alive {
			t.Errorf("run %d is %+v, want %+v", i, got, w)
		}
	}

	if !runs[3].SignIn.Probed() || runs[4].SignIn.Probed() || !runs[0].EndedAt.IsZero() {
		t.Errorf("probed reads %t and %t, and the open run ended at %s", runs[3].SignIn.Probed(),
			runs[4].SignIn.Probed(), runs[0].EndedAt)
	}

	// ENDED, NEVER PROBED, WITHIN THE KEEPING (a week, two): not probed, never said not kept.
	endedSession(t, f.a, sessionOf(t, f.a, unprobed.ID))
	endedSession(t, f.a, sessionOf(t, f.a, reader.ID))
	f.clock.advance(10 * 24 * time.Hour)

	runs, _ = contextRunsOf(t, f.a, f.app.ID, c.ID, MaxContextRuns)
	if len(runs) != 5 || runs[1].SessionID != unprobed.ID || runs[1].Egress != browser.EgressNotProbed {
		t.Errorf("ten days after it ended the unprobed run reads %+v", runs[1])
	}

	// ANOTHER CONTEXT'S RUNS ARE ITS OWN, and two started at one instant are both paged, once each.
	c2 := newContext(t, f.a, f.app, "runs-2")
	twins := []browser.Session{
		runningContextSession(t, f.a, contextSessionRequest(t, f.a, f.app, f.g, c2.ID, false)),
		runningContextSession(t, f.a, contextSessionRequest(t, f.a, f.app, f.g, c2.ID, false)),
	}

	got, pages := contextRunsOf(t, f.a, f.app.ID, c2.ID, 1)
	if pages != 2 || len(got) != 2 || got[0].SessionID == got[1].SessionID ||
		!got[0].CreatedAt.Equal(got[1].CreatedAt) {
		t.Errorf("two runs of one instant paged one at a time read %+v in %d pages", got, pages)
	}

	for _, s := range twins {
		if got[0].SessionID != s.ID && got[1].SessionID != s.ID {
			t.Errorf("run %s was not paged", s.ID)
		}

		endedSession(t, f.a, sessionOf(t, f.a, s.ID))
	}

	if runs, _ = contextRunsOf(t, f.a, f.app.ID, c.ID, MaxContextRuns); len(runs) != 5 {
		t.Errorf("another context's sessions changed this one's runs: %d", len(runs))
	}

	// ANOTHER APPLICATION'S CONTEXT HAS NO RUNS.
	other, err := f.a.CreateApplication(ctx, NewApplication{Name: "another",
		Owner:  ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas: appQuotas, Ceilings: appCeilings, By: "operator ops"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	if page, next, err := f.a.ContextRuns(ctx, other.ID, c.ID, ContextRunPlace{}, MaxContextRuns); err != nil ||
		len(page) != 0 || next != nil {
		t.Errorf("another application read %+v (next %v), %v", page, next, err)
	}

	// PAST THE KEEPING ITS ANSWER AND ITS ADDRESS ARE FORGOTTEN, each said not kept, never not
	// probed: the next slot, skipped here, prunes a keep-alive's runs, and the retention its address.
	f.clock.advance(SessionEgressKept + time.Hour)

	k = keepAliveOf(t, f, c.ID)
	if err := f.a.SkipKeepAliveSlot(ctx, c.ID, k.Epoch, k.NextAt, browser.RunLocked, k.NextAt.Add(k.Every)); err != nil {
		t.Fatalf("SkipKeepAliveSlot: %v", err)
	}

	if _, err := f.a.ForgetSessionEgressBefore(ctx, f.clock.Now().Add(-SessionEgressKept)); err != nil {
		t.Fatalf("ForgetSessionEgressBefore: %v", err)
	}

	runs, _ = contextRunsOf(t, f.a, f.app.ID, c.ID, MaxContextRuns)
	if len(runs) != 5 || runs[3].SessionID != alive.ID || runs[3].SignIn != browser.RunSignInNotKept ||
		runs[3].Egress != browser.EgressNotKept || runs[3].SignIn.Probed() {
		t.Errorf("past the keeping the keep-alive's run reads %+v", runs[3])
	}

	for _, limit := range []int{0, MaxContextRuns + 1} {
		if _, _, err := f.a.ContextRuns(ctx, f.app.ID, c.ID, ContextRunPlace{}, limit); err == nil {
			t.Errorf("a page of %d runs was read", limit)
		}
	}

	if _, _, err := f.a.ContextRuns(ctx, f.app.ID, "not an id", ContextRunPlace{}, 1); !errors.Is(err,
		ErrBrowserContextNotFound) {
		t.Errorf("a context that is no id answered %v", err)
	}
}

// A CONTEXT'S LAST ADDRESS IS ITS SAVER'S, KEPT AS LONG AS ITS SAVE IS ITS CONTEXT'S (#1565): the
// view names the session that wrote its READY version and what was measured of it, never another
// run's; past the keeping every other run's address is forgotten, said not kept, while the
// saver's stays; and a context saved again by an unmeasured session has no address, not its old one.
func TestAContextsLastAddressIsItsSaversAndOutlivesTheKeeping(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixture(t)
	ctx := t.Context()
	saver := netip.MustParseAddr("8.8.8.8")

	c := newContext(t, f.a, f.app, "last")

	if got := contextOf(t, f.a, c.ID).Egress; got != nil {
		t.Errorf("a context with no READY version has an address: %+v", got)
	}

	saved := f.measuredVersion(t, c.ID, saver)
	f.clock.advance(time.Minute)

	later := runningContextSession(t, f.a, contextSessionRequest(t, f.a, f.app, f.g, c.ID, true))
	measure(t, f.a, later.ID, netip.MustParseAddr("9.9.9.9"))
	endedSession(t, f.a, later)

	if got := contextOf(t, f.a, c.ID).Egress; got == nil || got.Session != saved.ID ||
		got.Egress != browser.EgressMeasured || got.Address != saver.String() {
		t.Fatalf("the context's last address is %+v, want its saver's %s", got, saver)
	}

	f.clock.advance(SessionEgressKept + time.Hour)

	if _, err := f.a.ForgetSessionEgressBefore(ctx, f.clock.Now().Add(-SessionEgressKept)); err != nil {
		t.Fatalf("ForgetSessionEgressBefore: %v", err)
	}

	if got := contextOf(t, f.a, c.ID).Egress; got == nil || got.Address != saver.String() {
		t.Errorf("past the keeping the context's last address is %+v, want its saver's still", got)
	}

	runs, _ := contextRunsOf(t, f.a, f.app.ID, c.ID, MaxContextRuns)
	if len(runs) != 2 || runs[0].SessionID != later.ID || runs[0].Egress != browser.EgressNotKept ||
		runs[1].Egress != browser.EgressMeasured {
		t.Errorf("past the keeping the runs read %+v; want the later run's address not kept and the saver's", runs)
	}

	// SAVED AGAIN BY A SESSION NO PROBE WAS MADE FOR: no address, never the old one.
	f.newVersion(t, c.ID)

	if got := contextOf(t, f.a, c.ID).Egress; got == nil || got.Session == saved.ID ||
		got.Egress != browser.EgressNotProbed || got.Address != "" {
		t.Errorf("saved by an unprobed session the context's last address is %+v", got)
	}

	// AND THE OLD SAVER'S, NO LONGER ITS CONTEXT'S, IS FORGOTTEN AT THE NEXT PASS.
	if n, err := f.a.ForgetSessionEgressBefore(ctx, f.clock.Now().Add(-SessionEgressKept)); err != nil || n != 1 {
		t.Errorf("the old saver's address: forgot %d, %v; want 1", n, err)
	}

	// THE SAVER WITH NO ROW, PAST THE KEEPING, WAS NEVER PROBED: its address is never forgotten, so
	// its runs say not probed, as its context does, never not kept.
	writer := contextOf(t, f.a, c.ID).Ready.SessionID
	f.clock.advance(SessionEgressKept + time.Hour)

	runs, _ = contextRunsOf(t, f.a, f.app.ID, c.ID, MaxContextRuns)
	if len(runs) != 3 || runs[0].SessionID != writer || runs[0].Egress != browser.EgressNotProbed {
		t.Errorf("past the keeping the unprobed saver's run reads %+v", runs[0])
	}

	// SAVED BY A SESSION PROBED WITH NOTHING RECORDED: unmeasured, its own state.
	probed := f.measuredVersion(t, c.ID, netip.Addr{})

	if got := contextOf(t, f.a, c.ID).Egress; got == nil || got.Session != probed.ID ||
		got.Egress != browser.EgressUnmeasured || got.Address != "" {
		t.Errorf("saved by a probed, unmeasured session the context's last address is %+v", got)
	}
}

// AN ADDRESS THE LEDGER HOLDS THAT BILLET DID NOT WRITE IS SAID UNREADABLE, AND FAILS NOTHING ELSE OF
// ITS CONTEXT (#1565): its view and its runs read, and it is deleted, as before.
func TestAnUnreadableAddressFailsNothingOfItsContext(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixture(t)
	ctx := t.Context()

	c := newContext(t, f.a, f.app, "unreadable")
	saved := f.measuredVersion(t, c.ID, netip.MustParseAddr("8.8.8.8"))

	// NOT AN ADDRESS, AN IPv4 ADDRESS MAPPED INTO IPv6, AND AN IPv6 ONE: none is what billet writes.
	for _, odd := range []string{"8.8.8.8x", "::ffff:8.8.8.8", "2001:db8::1"} {
		if err := f.a.db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE browser_session_egress SET address = $1 WHERE session_id = $2`, odd,
				saved.ID)

			return err
		}); err != nil {
			t.Fatal(err)
		}

		if got := contextOf(t, f.a, c.ID).Egress; got == nil || got.Egress != browser.EgressUnreadable ||
			got.Address != "" {
			t.Errorf("the context's last address %q reads %+v", odd, got)
		}

		runs, _ := contextRunsOf(t, f.a, f.app.ID, c.ID, MaxContextRuns)
		if len(runs) != 1 || runs[0].Egress != browser.EgressUnreadable || runs[0].Address != "" {
			t.Errorf("the run's address %q reads %+v", odd, runs)
		}

		// AND THE SESSION'S OWN READ SAYS IT UNKNOWN, never failing.
		if got, err := f.a.BrowserSessionEgress(ctx, saved.ID); err != nil || got.Address.IsValid() {
			t.Errorf("the session's own read of %q is %+v, %v", odd, got, err)
		}
	}

	// A SESSION STILL STARTS FROM IT; and a creation that does not read as billet writes it ends a page
	// in an error, never in a place that begins the runs again or holds that row.
	odd := runningContextSession(t, f.a, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))

	for _, created := range []string{"2999-99-99", f.clock.Now().In(time.FixedZone("", 3600)).Format(
		"2006-01-02T15:04:05.000000000-07:00")} {
		if err := f.a.db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE browser_sessions SET created_at = $1 WHERE id = $2`, created, odd.ID)

			return err
		}); err != nil {
			t.Fatal(err)
		}

		if page, next, err := f.a.ContextRuns(ctx, f.app.ID, c.ID, ContextRunPlace{}, 1); err == nil {
			t.Errorf("a page ending at a creation %q answered %+v and %+v", created, page, next)
		}
	}

	endedSession(t, f.a, sessionOf(t, f.a, odd.ID))

	if _, err := f.a.DeleteBrowserContextOf(ctx, f.app.ID, c.ID, "application"); err != nil {
		t.Errorf("a context whose saver's address is unreadable could not be deleted: %v", err)
	}
}

// A KEEP-ALIVE'S ANSWER BILLET DID NOT WRITE IS SAID UNREADABLE (#1565), never an answer, and fails
// nothing else of its run.
func TestAKeepAlivesUnreadableAnswerIsSaidSo(t *testing.T) {
	t.Parallel()

	for _, r := range []ledgerdb.ListBrowserContextRunsRow{
		{ID: "s1", KeepAliveRun: "k1", RunKept: 1, Answer: "maybe"},
		{ID: "s2", KeepAliveRun: "k2", RunKept: 1, Answer: "unknown", Reason: "a guest's own words"},
	} {
		if got := contextRunFrom(&r, time.Now(), ""); got.SignIn != browser.RunSignInUnreadable ||
			got.SignInReason != "" || got.SignIn.Probed() {
			t.Errorf("the answer %q (%q) reads %+v", r.Answer, r.Reason, got)
		}
	}
}
