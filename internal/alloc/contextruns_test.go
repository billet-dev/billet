package alloc

import (
	"database/sql"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/state"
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

	rows := []ledgerdb.ListBrowserContextRunsRow{
		{ID: "s1", KeepAliveRun: "k1", RunKept: 1, Answer: "maybe"},
		{ID: "s2", KeepAliveRun: "k2", RunKept: 1, Answer: "unknown", Reason: "a guest's own words"},
	}

	for i := range rows {
		r := &rows[i]
		if got := contextRunFrom(r, time.Now(), ""); got.SignIn != browser.RunSignInUnreadable ||
			got.SignInReason != "" || got.SignIn.Probed() {
			t.Errorf("the answer %q (%q) reads %+v", r.Answer, r.Reason, got)
		}
	}
}

// atEgress sets each host's most recently measured address, as RecordSessionEgress leaves it.
func atEgress(t *testing.T, a *Allocator, hosts map[string]string) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `DELETE FROM node_egress`); err != nil {
			return err
		}

		for node, addr := range hosts {
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO node_egress (node, address, measured_at, session_id)
				VALUES ($1, $2, $3, 's')`, node, addr, ts(a.now())); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// preferenceOfRun is session's run's preference among context id's runs.
func preferenceOfRun(t *testing.T, a *Allocator, app, id, session string) browser.EgressPreference {
	t.Helper()

	runs, _ := contextRunsOf(t, a, app, id, MaxContextRuns)
	for i := range runs {
		if runs[i].SessionID == session {
			return runs[i].Preference
		}
	}

	t.Fatalf("session %s is not among context %s's runs", session, id)

	return ""
}

// A CONTEXT'S SESSION IS PLACED AT ITS LAST ADDRESS WHERE A HOST THERE HAS ROOM, AND OTHERWISE AS ANY
// OTHER, NEVER REFUSED (#1565): with two hosts free, the placer's own rule fills the smaller first,
// yet a context whose last address is the larger's is placed there, by a key and by its keep-alive
// alike; with the address's host gone it is placed by the rule and says its last address was
// unavailable; with no host known at it, says so; and a session of a context with no last address
// says nothing.
func TestAContextsSessionIsPlacedAtItsLastAddressWhereItCanBe(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixture(t)
	ctx := t.Context()
	last := netip.MustParseAddr("8.8.8.8")

	// A SMALLER HOST, WHICH THE PLACER'S OWN RULE FILLS FIRST.
	registerBrowserHost(t, f.a, "small", KeepAliveWireVersion, 4, true)

	// SHARED THROUGH ITS STORE, so either host may restore it.
	if err := f.a.MarkGoldenShared(ctx, f.g.ID); err != nil {
		t.Fatal(err)
	}

	c := newContext(t, f.a, f.app, "sticky")
	f.measuredVersion(t, c.ID, last)
	atEgress(t, f.a, map[string]string{wsHost: last.String(), "small": "9.9.9.9"})

	// NO CONTEXT, NO PREFERENCE: the rule's own choice is the smaller host.
	free, cmp, err := f.a.CreateBrowserSession(ctx, aSessionRequest(f.app, f.g))
	if err != nil || cmp.Node != "small" {
		t.Fatalf("a session of no context was placed on %q, %v; want the rule's own choice, small", cmp.Node, err)
	}

	endedSession(t, f.a, free)

	s, cmp, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	if err != nil || cmp.Node != wsHost || preferenceOfRun(t, f.a, f.app.ID, c.ID, s.ID) !=
		browser.PreferenceAtLastAddress {
		t.Fatalf("the context's session was placed on %q, %v; want %s, at its last address", cmp.Node, err, wsHost)
	}

	endedSession(t, f.a, s)

	// A KEEP-ALIVE'S SESSION PREFERS IT ALIKE.
	k := f.set(t, contextOf(t, f.a, c.ID).Context)

	alive, _, err := f.a.FireKeepAlive(ctx, f.fireOf(t, k, time.Hour, 10))
	if err != nil {
		t.Fatalf("FireKeepAlive: %v", err)
	}

	placed, err := f.a.WorkspaceCompute(ctx, alive.ComputeID)
	if err != nil {
		t.Fatal(err)
	}

	if node := placed.Node; node != wsHost ||
		preferenceOfRun(t, f.a, f.app.ID, c.ID, alive.ID) != browser.PreferenceAtLastAddress {
		t.Errorf("the keep-alive's session was placed on %q; want %s, at its last address", node, wsHost)
	}

	endedSession(t, f.a, sessionOf(t, f.a, alive.ID))

	// A HOST THAT DOES NOT STAND IS NONE AT IT: placed by the rule, no host at its last address.
	atEgress(t, f.a, map[string]string{"gone": last.String(), "small": "9.9.9.9"})

	elsewhere, cmp, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	if err != nil || cmp.Node != "small" || preferenceOfRun(t, f.a, f.app.ID, c.ID, elsewhere.ID) !=
		browser.PreferenceNoHostAtLastAddress {
		t.Errorf("with its address's host gone the session was placed on %q, %v, preferring %q", cmp.Node, err,
			preferenceOfRun(t, f.a, f.app.ID, c.ID, elsewhere.ID))
	}

	endedSession(t, f.a, elsewhere)

	// ITS HOST ADMITTED AND FULL: placed where there is room, never refused or held, and said so.
	registerBrowserHostAt(t, f.a, KeepAliveWireVersion, 2)
	atEgress(t, f.a, map[string]string{wsHost: last.String(), "small": "9.9.9.9"})

	filler, cmp, err := f.a.CreateBrowserSession(ctx, aSessionRequest(f.app, f.g))
	if err != nil || cmp.Node != wsHost {
		t.Fatalf("the filler was placed on %q, %v; want %s, the fuller host", cmp.Node, err, wsHost)
	}

	full, cmp, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	if err != nil || cmp.Node != "small" || preferenceOfRun(t, f.a, f.app.ID, c.ID, full.ID) !=
		browser.PreferenceLastAddressUnavailable {
		t.Errorf("with its address's host full the session was placed on %q, %v, preferring %q", cmp.Node, err,
			preferenceOfRun(t, f.a, f.app.ID, c.ID, full.ID))
	}

	endedSession(t, f.a, full)
	endedSession(t, f.a, filler)
	registerBrowserHostAt(t, f.a, KeepAliveWireVersion, 8)

	// A DECOMMISSIONED HOST AT IT IS NONE: no host at its last address, never one that could not take it.
	// AS AN OPERATOR DOES, past a host still talking (Force): it is drained and taken out of placement.
	if _, err := f.a.Decommission(ctx, DecommissionRequest{Node: "small", Actor: "ops", Force: true}); err != nil {
		t.Fatalf("Decommission: %v", err)
	}

	atEgress(t, f.a, map[string]string{"small": last.String()})

	retired, cmp, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	if err != nil || cmp.Node != wsHost ||
		preferenceOfRun(t, f.a, f.app.ID, c.ID, retired.ID) != browser.PreferenceNoHostAtLastAddress {
		t.Errorf("with its address's host decommissioned the session was placed on %q, %v, preferring %q", cmp.Node,
			err, preferenceOfRun(t, f.a, f.app.ID, c.ID, retired.ID))
	}

	endedSession(t, f.a, retired)

	// NO HOST KNOWN AT IT.
	atEgress(t, f.a, map[string]string{"small": "9.9.9.9"})

	unknown, _, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	if err != nil || preferenceOfRun(t, f.a, f.app.ID, c.ID, unknown.ID) != browser.PreferenceNoHostAtLastAddress {
		t.Errorf("with no host at its address the session answered %v, preferring %q", err,
			preferenceOfRun(t, f.a, f.app.ID, c.ID, unknown.ID))
	}

	endedSession(t, f.a, unknown)

	// A CONTEXT WITH NO LAST ADDRESS PREFERS NOTHING.
	bare := newContext(t, f.a, f.app, "bare")

	none, _, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, bare.ID, false))
	if err != nil || preferenceOfRun(t, f.a, f.app.ID, bare.ID, none.ID) != browser.PreferenceNone {
		t.Errorf("a context with no last address answered %v, preferring %q", err,
			preferenceOfRun(t, f.a, f.app.ID, bare.ID, none.ID))
	}

	endedSession(t, f.a, none)

	// SAVED BY A SESSION NOT MEASURED: its last address is unknown, so it prefers nothing, never a host
	// at no address.
	f.newVersion(t, bare.ID)

	unmeasured, _, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, bare.ID, false))
	if err != nil || preferenceOfRun(t, f.a, f.app.ID, bare.ID, unmeasured.ID) != browser.PreferenceNone {
		t.Errorf("a context saved unmeasured answered %v, preferring %q", err,
			preferenceOfRun(t, f.a, f.app.ID, bare.ID, unmeasured.ID))
	}
}

// A HOST'S ADDRESS IS ITS MOST RECENT MEASUREMENT (#1565): recorded with its session's, from the host
// its session was placed on, a later one replacing it, never an earlier.
func TestAHostsAddressIsItsMostRecentMeasurement(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixture(t)
	ctx := t.Context()
	c := newContext(t, f.a, f.app, "host")

	at := func(addr string) []string {
		t.Helper()

		var nodes []string

		if err := f.a.db.View(ctx, func(q querier) error {
			var err error
			nodes, err = state.ReadQueries(q).ListNodesAtEgress(ctx, addr)

			return err
		}); err != nil {
			t.Fatal(err)
		}

		return nodes
	}

	first := runningContextSession(t, f.a, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	firstProbe, err := f.a.SessionEgressProbe(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}

	f.clock.advance(time.Minute)

	second := runningContextSession(t, f.a, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	measure(t, f.a, second.ID, netip.MustParseAddr("9.9.9.9"))

	if got := at("9.9.9.9"); !slices.Equal(got, []string{wsHost}) {
		t.Fatalf("after a measurement the host at 9.9.9.9 is %v, want %s", got, wsHost)
	}

	if got := hostEgressRow(t, f.a, wsHost); got != "9.9.9.9 "+ts(f.clock.Now())+" "+second.ID {
		t.Errorf("the host's row reads %q, want the second session's measurement", got)
	}

	// THE SAME INSTANT AGAIN REPLACES IT: no older, so a later record of it is the host's.
	endedSession(t, f.a, second)

	equal := runningContextSession(t, f.a, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	measure(t, f.a, equal.ID, netip.MustParseAddr("9.9.9.10"))
	endedSession(t, f.a, equal)

	if got := hostEgressRow(t, f.a, wsHost); got != "9.9.9.10 "+ts(f.clock.Now())+" "+equal.ID {
		t.Errorf("a measurement at the same instant left the host's row %q", got)
	}

	back := runningContextSession(t, f.a, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	measure(t, f.a, back.ID, netip.MustParseAddr("9.9.9.9"))
	endedSession(t, f.a, back)

	// AN EARLIER MEASUREMENT RECORDED LATER never replaces it: the probe made first, answered last,
	// at the clock it is answered at, which is no earlier; so it is put back to before.
	f.clock.advance(-time.Second)

	if err := f.a.RecordSessionEgress(ctx, firstProbe, netip.MustParseAddr("8.8.8.8")); err != nil {
		t.Fatalf("RecordSessionEgress: %v", err)
	}

	if got, earlier := at("9.9.9.9"), at("8.8.8.8"); !slices.Equal(got, []string{wsHost}) || len(earlier) != 0 {
		t.Errorf("an earlier measurement replaced a later one: at 9.9.9.9 %v, at 8.8.8.8 %v", got, earlier)
	}

	f.clock.advance(time.Minute)

	third := runningContextSession(t, f.a, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	measure(t, f.a, third.ID, netip.MustParseAddr("8.8.4.4"))

	if got, old := at("8.8.4.4"), at("9.9.9.9"); !slices.Equal(got, []string{wsHost}) || len(old) != 0 {
		t.Errorf("a later measurement: at 8.8.4.4 %v, at 9.9.9.9 %v; want it replaced", got, old)
	}
}

// hostEgressRow is node's node_egress row as "address measured_at session_id", empty for none.
func hostEgressRow(t *testing.T, a *Allocator, node string) string {
	t.Helper()

	var out string

	if err := a.db.View(t.Context(), func(q querier) error {
		var addr, at, session string

		err := q.QueryRowContext(t.Context(), `SELECT address, measured_at, session_id FROM node_egress WHERE node = $1`,
			node).Scan(&addr, &at, &session)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		out = addr + " " + at + " " + session

		return err
	}); err != nil {
		t.Fatal(err)
	}

	return out
}

// A PREFERENCE BILLET DID NOT WRITE IS SAID UNREADABLE (#1565), never one of its words.
func TestAnUnreadablePreferenceIsSaidSo(t *testing.T) {
	t.Parallel()

	for word, want := range map[string]browser.EgressPreference{"": browser.PreferenceNone,
		"at_last_address": browser.PreferenceAtLastAddress, "not_recorded": browser.PreferenceNotRecorded,
		"somewhere": browser.PreferenceUnreadable, "unreadable": browser.PreferenceUnreadable} {
		if got := contextRunFrom(&ledgerdb.ListBrowserContextRunsRow{ID: "s", EgressPreference: word}, time.Now(),
			"").Preference; got != want {
			t.Errorf("the recorded preference %q reads %q, want %q", word, got, want)
		}
	}
}
