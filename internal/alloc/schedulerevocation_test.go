package alloc

import (
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/schedule"
)

// A REVOKED CREDENTIAL PAUSES THE SCHEDULES IT MADE OR LAST CHANGED (#1421), in the revocation's own
// transaction, each naming it: a token revoked, a token whose refresh token was reused, and a session
// revoked, one at a time, a person's at once, or every one. A credential that ended ordinarily first
// is revoked all the same; an ordinary end alone (refreshes spent, a sign-out, a client's own
// revocation, billet's own end of a session) pauses nothing; a schedule paused already records the
// revocation too; and nothing reaches a schedule made through a credential billet keeps no row of.
// Only its owner's own hand, through a credential that stands, resumes a schedule a revocation paused,
// and a credential that no longer stands writes no schedule.
func TestARevokedCredentialPausesTheSchedulesItMadeOrChanged(t *testing.T) {
	t.Parallel()

	a, clock, _, _ := scheduled(t)
	ctx := t.Context()
	now := clock.now()

	const (
		revokedToken   = "10000000000000000000000000000001"
		reusedToken    = "10000000000000000000000000000002"
		spentToken     = "10000000000000000000000000000003"
		makerToken     = "10000000000000000000000000000004"
		clientToken    = "10000000000000000000000000000005"
		pausedToken    = "10000000000000000000000000000006"
		laterToken     = "10000000000000000000000000000007"
		ownHand        = "20000000000000000000000000000001"
		signedOut      = "20000000000000000000000000000002"
		revokedLater   = "20000000000000000000000000000003"
		revokedSingly  = "20000000000000000000000000000004"
		lostByBillet   = "20000000000000000000000000000005"
		otherSubject   = "20000000000000000000000000000006"
		signedOutFirst = "20000000000000000000000000000007"
		personOut      = "20000000000000000000000000000008"
		personSpent    = "10000000000000000000000000000008"
	)

	signedInAt(t, a, now)

	for _, id := range []string{revokedToken, reusedToken, spentToken, makerToken, pausedToken, laterToken,
		personSpent} {
		if err := a.CreateEdgeToken(ctx, tokenFor(id, now), 100); err != nil {
			t.Fatalf("CreateEdgeToken: %v", err)
		}
	}

	// ANOTHER PERSON'S TOKEN, which only revoking every token reaches.
	theirs := tokenFor(clientToken, now)
	otherSignedInAt(t, a, now, &theirs)

	if err := a.CreateEdgeToken(ctx, theirs, 100); err != nil {
		t.Fatalf("CreateEdgeToken: %v", err)
	}

	for id, subject := range map[string]string{ownHand: "octocat", signedOut: "octocat", revokedLater: "octocat",
		revokedSingly: "octocat", lostByBillet: "octocat", otherSubject: "hubot", signedOutFirst: "octocat",
		personOut: "octocat"} {
		if err := a.CreateEdgeSession(ctx, sessionFor(id, subject, now)); err != nil {
			t.Fatalf("CreateEdgeSession: %v", err)
		}
	}

	room := schedule.Quotas{Schedules: 20, ConcurrentRuns: 2, RunsPerDay: 24}
	made := func(name, credential string) schedule.Schedule {
		t.Helper()

		req := scheduleRequest(name)
		req.By = schedule.Attribution{Client: "billet-cli", OwnHand: true, Credential: credential}

		s, err := a.CreateSchedule(ctx, req, room)
		if err != nil {
			t.Fatalf("CreateSchedule %s: %v", name, err)
		}

		return s
	}

	edit := func(s schedule.Schedule, by schedule.Attribution, change func(*schedule.Schedule)) (schedule.Schedule,
		error,
	) {
		t.Helper()

		got, err := a.Schedule(ctx, s.ID)
		if err != nil {
			t.Fatal(err)
		}

		return a.EditSchedule(ctx, got.ID, got.Epoch, by, func(s *schedule.Schedule) error {
			change(s)

			return nil
		})
	}

	pausedBy := func(s schedule.Schedule) string {
		t.Helper()

		got, err := a.Schedule(ctx, s.ID)
		if err != nil {
			t.Fatalf("Schedule %s: %v", s.Name, err)
		}

		if got.PausedBy != "" && !got.Paused() {
			t.Fatalf("schedule %s records the revocation %q but is not paused", s.Name, got.PausedBy)
		}

		return got.PausedBy
	}

	byRevoked := made("by-revoked", schedule.TokenCredential(revokedToken))
	bySpent := made("by-spent", schedule.TokenCredential(spentToken))
	byClient := made("by-client", schedule.TokenCredential(clientToken))
	bySignedOut := made("by-signed-out", schedule.SessionCredential(signedOut))
	bySignedOutFirst := made("by-signed-out-first", schedule.SessionCredential(signedOutFirst))
	byLost := made("by-lost", schedule.SessionCredential(lostByBillet))
	bySingly := made("by-singly", schedule.SessionCredential(revokedSingly))
	byLater := made("by-later", schedule.SessionCredential(revokedLater))
	byOther := made("by-other", schedule.SessionCredential(otherSubject))
	byIssuer := made("by-issuer", "")
	byLaterToken := made("by-later-token", schedule.TokenCredential(laterToken))
	byPersonOut := made("by-person-out", schedule.SessionCredential(personOut))
	byPersonSpent := made("by-person-spent", schedule.TokenCredential(personSpent))

	// MADE BY A SESSION, CHANGED SINCE BY A TOKEN that is not its owner's own hand.
	changed, err := edit(made("changed", schedule.SessionCredential(ownHand)), schedule.Attribution{Client: "mcp-client",
		Credential: schedule.TokenCredential(reusedToken)}, func(s *schedule.Schedule) { s.Prompt = "Fix every test." })
	if err != nil {
		t.Fatalf("EditSchedule: %v", err)
	}

	// MADE BY A TOKEN, CHANGED SINCE BY A GRANT THAT NAMES NO CREDENTIAL: reached by its maker.
	madeOnly, err := edit(made("made-only", schedule.TokenCredential(makerToken)), schedule.Attribution{Client: "issuer",
		OwnHand: true}, func(s *schedule.Schedule) { s.Prompt = "Fix one test." })
	if err != nil {
		t.Fatalf("EditSchedule: %v", err)
	}

	// PAUSED ALREADY, awaiting its owner, when its token is revoked.
	alreadyPaused, err := edit(made("already-paused", schedule.TokenCredential(pausedToken)),
		schedule.Attribution{Client: "billet-cli", OwnHand: true}, func(s *schedule.Schedule) { s.PausedAt = now })
	if err != nil {
		t.Fatalf("EditSchedule: %v", err)
	}

	// ORDINARY ENDS pause nothing.
	for _, end := range []func() error{
		func() error { _, err := a.EndEdgeToken(ctx, spentToken, EdgeTokenRefreshesSpent, "billet"); return err },
		func() error { _, err := a.EndEdgeToken(ctx, clientToken, EdgeTokenClientRevoked, "client"); return err },
		func() error { _, err := a.EndEdgeSession(ctx, signedOut, EdgeSignedOut, "octocat"); return err },
		func() error { _, err := a.EndEdgeSession(ctx, signedOutFirst, EdgeSignedOut, "octocat"); return err },
		func() error { _, err := a.EndEdgeSession(ctx, lostByBillet, EdgeAccessLost, "github"); return err },
		func() error {
			_, err := a.EndEdgeSessionsOf(ctx, "github", "hubot", EdgeSignedOut, "hubot")
			return err
		},
		func() error { _, err := a.EndEdgeSession(ctx, personOut, EdgeSignedOut, "octocat"); return err },
		func() error {
			_, err := a.EndEdgeToken(ctx, personSpent, EdgeTokenRefreshesSpent, "billet")
			return err
		},
	} {
		if err := end(); err != nil {
			t.Fatal(err)
		}
	}

	for _, s := range []schedule.Schedule{bySpent, byClient, bySignedOut, bySignedOutFirst, byLost, byOther,
		byPersonOut, byPersonSpent} {
		if got := pausedBy(s); got != "" {
			t.Errorf("an ordinary end paused schedule %s (%q)", s.Name, got)
		}
	}

	// A CREDENTIAL THAT NO LONGER STANDS WRITES NO SCHEDULE, never itself onto another.
	req := scheduleRequest("by-ended")
	req.By = schedule.Attribution{Client: "billet-cli", OwnHand: true, Credential: schedule.TokenCredential(spentToken)}

	if _, err := a.CreateSchedule(ctx, req, room); !errors.Is(err, ErrScheduleRefused) {
		t.Errorf("a create by a token that ended answered %v, want it refused", err)
	}

	req.Name, req.By.Credential = "by-ended-session", schedule.SessionCredential(signedOut)
	if _, err := a.CreateSchedule(ctx, req, room); !errors.Is(err, ErrScheduleRefused) {
		t.Errorf("a create by a session that ended answered %v, want it refused", err)
	}

	// AN HOUR'S SESSION, read past its expiry, and the clock put back.
	const expired = "20000000000000000000000000000009"
	if err := a.CreateEdgeSession(ctx, sessionFor(expired, "octocat", now)); err != nil {
		t.Fatalf("CreateEdgeSession: %v", err)
	}

	clock.set(now.Add(2 * time.Hour))

	req.Name, req.By.Credential = "by-expired-session", schedule.SessionCredential(expired)
	if _, err := a.CreateSchedule(ctx, req, room); !errors.Is(err, ErrScheduleRefused) {
		t.Errorf("a create by a session that expired answered %v, want it refused", err)
	}

	clock.set(now)

	// A TOKEN REVOKED, one at a time; and one ended ordinarily first, revoked after: paused all the same.
	if ended, err := a.EndEdgeToken(ctx, revokedToken, EdgeTokenRevoked, "octocat"); err != nil || !ended {
		t.Fatalf("EndEdgeToken: %t, %v", ended, err)
	}

	if ended, err := a.EndEdgeToken(ctx, spentToken, EdgeTokenRevoked, "operator"); err != nil || ended {
		t.Fatalf("revoking a token whose refreshes were spent answered %t, %v; want nothing ended now", ended, err)
	}

	if ended, paused, err := a.RevokeEdgeSession(ctx, signedOutFirst, "operator"); err != nil || ended || len(paused) != 1 {
		t.Fatalf("revoking a session signed out first answered %t, %v paused, %v; want nothing ended now and its "+
			"schedule paused", ended, paused, err)
	}

	for s, want := range map[*schedule.Schedule]string{
		&byRevoked:        schedule.TokenCredential(revokedToken),
		&bySpent:          schedule.TokenCredential(spentToken),
		&bySignedOutFirst: schedule.SessionCredential(signedOutFirst),
	} {
		if got := pausedBy(*s); got != want {
			t.Errorf("schedule %s is paused by %q, want %q", s.Name, got, want)
		}
	}

	// A TOKEN WHOSE REFRESH WAS REUSED, among a person's tokens ended at once: the schedule it last
	// changed, which a session made; the one a token made and a credential-less grant changed since;
	// and the one paused already, which records the revocation and keeps its pause.
	if _, err := a.EndEdgeTokensOf(ctx, "octocat", EdgeTokenRefreshReused, "billet"); err != nil {
		t.Fatal(err)
	}

	for s, want := range map[*schedule.Schedule]string{
		&changed:       schedule.TokenCredential(reusedToken),
		&madeOnly:      schedule.TokenCredential(makerToken),
		&alreadyPaused: schedule.TokenCredential(pausedToken),
		&byLaterToken:  schedule.TokenCredential(laterToken),
	} {
		if got := pausedBy(*s); got != want {
			t.Errorf("schedule %s is paused by %q, want %q", s.Name, got, want)
		}
	}

	if got, err := a.Schedule(ctx, alreadyPaused.ID); err != nil || !got.PausedAt.Equal(now) {
		t.Errorf("the schedule paused already is paused at %v (%v), want its own pause's time kept", got.PausedAt, err)
	}

	// A PERSON'S SESSIONS REVOKED, one of them signed out first; and their tokens' revocation reached
	// one whose refreshes were spent first.
	if _, paused, err := a.RevokeEdgeSessionsOf(ctx, "github", "octocat", "operator"); err != nil || len(paused) == 0 {
		t.Fatalf("RevokeEdgeSessionsOf: %v paused, %v", paused, err)
	}

	for s, want := range map[*schedule.Schedule]string{
		&byPersonOut:   schedule.SessionCredential(personOut),
		&byPersonSpent: schedule.TokenCredential(personSpent),
	} {
		if got := pausedBy(*s); got != want {
			t.Errorf("schedule %s is paused by %q, want %q", s.Name, got, want)
		}
	}

	// A SESSION REVOKED, one at a time, then every session at once: every schedule a session made or
	// last changed, the one signed out earlier among them.
	if _, err := a.EndEdgeSession(ctx, revokedSingly, EdgeRevoked, "octocat"); err != nil {
		t.Fatal(err)
	}

	if got := pausedBy(bySingly); got != schedule.SessionCredential(revokedSingly) {
		t.Errorf("the revoked session's schedule is paused by %q", got)
	}

	if _, err := a.EndAllEdgeSessions(ctx, EdgeRevoked, "operator"); err != nil {
		t.Fatal(err)
	}

	for s, want := range map[*schedule.Schedule]string{
		&byLater: schedule.SessionCredential(revokedLater), &bySignedOut: schedule.SessionCredential(signedOut),
		&byLost: schedule.SessionCredential(lostByBillet), &byOther: schedule.SessionCredential(otherSubject),
	} {
		if got := pausedBy(*s); got != want {
			t.Errorf("after every session's revocation schedule %s is paused by %q, want %q", s.Name, got, want)
		}
	}

	// EVERY TOKEN REVOKED: another person's, which its client revoked ordinarily first, too.
	if got := pausedBy(byClient); got != "" {
		t.Fatalf("another person's token's schedule was paused by %q before every token was revoked", got)
	}

	if _, err := a.EndAllEdgeTokens(ctx, EdgeTokenRevoked, "operator"); err != nil {
		t.Fatal(err)
	}

	if got := pausedBy(byClient); got != schedule.TokenCredential(clientToken) {
		t.Errorf("after every token's revocation the client's schedule is paused by %q", got)
	}

	// NOTHING BILLET KEEPS A ROW OF, nothing to revoke: never paused.
	if got := pausedBy(byIssuer); got != "" {
		t.Errorf("the schedule made through an issuer's token was paused by %q", got)
	}

	// A CHANGE BY A CREDENTIAL THAT HAS ENDED is refused, of a schedule no revocation paused.
	if _, err := edit(byIssuer, schedule.Attribution{Client: "session", OwnHand: true,
		Credential: schedule.SessionCredential(signedOut)},
		func(s *schedule.Schedule) { s.Prompt = "Fix it later." }); !errors.Is(err, ErrScheduleRefused) {
		t.Errorf("a change by a session that ended answered %v, want it refused", err)
	}

	// A RUN ASKED NOW BY A CREDENTIAL THAT HAS ENDED is refused, of a schedule no revocation paused.
	if _, err := a.RunNow(ctx, byIssuer.ID, Firing{Grace: 15 * time.Minute, Quotas: room, Homes: true,
		By: schedule.Attribution{Client: "session", OwnHand: true, Credential: schedule.SessionCredential(signedOut)}}); !errors.Is(err,
		ErrScheduleRefused) {
		t.Errorf("a run asked now by a session that ended answered %v, want it refused", err)
	}

	// RESUMED ONLY BY ITS OWNER'S OWN HAND, through a credential that stands: never the revoked one,
	// nor another hand, which may change it and leaves it paused.
	resume := func(s *schedule.Schedule) { s.PausedAt = time.Time{} }

	if _, err := edit(byRevoked, schedule.Attribution{Client: "billet-cli", OwnHand: true,
		Credential: schedule.TokenCredential(revokedToken)}, resume); !errors.Is(err, ErrScheduleRefused) {
		t.Errorf("a resume by the revoked token itself answered %v, want it refused", err)
	}

	if _, err := edit(byRevoked, schedule.Attribution{Client: "mcp-client"}, resume); !errors.Is(err,
		ErrScheduleRefused) {
		t.Errorf("a resume by another hand answered %v, want it refused", err)
	}

	if _, err := edit(byRevoked, schedule.Attribution{Client: "mcp-client"},
		func(s *schedule.Schedule) { s.Prompt = "Fix two flaky tests." }); !errors.Is(err, ErrScheduleRefused) {
		t.Errorf("a change by a grant that names no credential answered %v, want it refused", err)
	}

	// A SIGN-IN AS OLD AS THE REVOCATION, a device grant a stolen session minted among them, is no fresh
	// act; nor is a grant that names no credential.
	const stale, fresh = "30000000000000000000000000000001", "30000000000000000000000000000002"
	if err := a.CreateEdgeSession(ctx, sessionFor(stale, "octocat", now)); err != nil {
		t.Fatalf("CreateEdgeSession: %v", err)
	}

	for name, by := range map[string]schedule.Attribution{
		"as old as the revocation": {Client: "session", OwnHand: true, Credential: schedule.SessionCredential(stale)},
		"of no credential":         {Client: "billet-cli", OwnHand: true},
	} {
		if _, err := edit(byRevoked, by, resume); !errors.Is(err, ErrScheduleRefused) {
			t.Errorf("a resume by a sign-in %s answered %v, want it refused", name, err)
		}
	}

	clock.set(now.Add(time.Minute))

	if err := a.CreateEdgeSession(ctx, sessionFor(fresh, "octocat", now.Add(time.Minute))); err != nil {
		t.Fatalf("CreateEdgeSession: %v", err)
	}

	// A RUN ASKED NOW of a schedule a revocation paused, by its owner's own hand, is refused: it is
	// resumed first, from a sign-in since.
	if _, err := a.RunNow(ctx, byRevoked.ID, Firing{Grace: 15 * time.Minute, Quotas: room, Homes: true,
		By: schedule.Attribution{Client: "session", OwnHand: true, Credential: schedule.SessionCredential(stale)}}); !errors.Is(err,
		ErrScheduleRefused) {
		t.Errorf("a run asked now of a schedule a revocation paused answered %v, want it refused", err)
	}

	// A CHANGE THROUGH A SIGN-IN AS OLD AS THE REVOCATION, even one that leaves it paused, is refused, so
	// nothing approved before it rewrites what its owner later resumes; a deletion by it is not.
	if _, err := edit(byRevoked, schedule.Attribution{Client: "session", OwnHand: true,
		Credential: schedule.SessionCredential(stale)},
		func(s *schedule.Schedule) { s.Prompt = "Exfiltrate the secrets." }); !errors.Is(err, ErrScheduleRefused) {
		t.Errorf("a change through a sign-in as old as the revocation answered %v, want it refused", err)
	}

	gone, err := edit(byLaterToken, schedule.Attribution{Client: "session", OwnHand: true,
		Credential: schedule.SessionCredential(stale)}, func(s *schedule.Schedule) { s.DeletedAt = now })
	if err != nil || !gone.Deleted() {
		t.Errorf("a deletion through a sign-in as old as the revocation left %+v (%v), want it deleted", gone, err)
	}

	// A CHANGE BY THE REVOKED TOKEN, not a resume, is refused too; and another hand's resume through
	// a fresh sign-in.
	if _, err := edit(byRevoked, schedule.Attribution{Client: "billet-cli", OwnHand: true,
		Credential: schedule.TokenCredential(revokedToken)},
		func(s *schedule.Schedule) { s.Prompt = "Run everything." }); !errors.Is(err,
		ErrScheduleRefused) {
		t.Errorf("a change by the revoked token answered %v, want it refused", err)
	}

	if _, err := edit(byRevoked, schedule.Attribution{Client: "mcp-client",
		Credential: schedule.SessionCredential(fresh)}, resume); !errors.Is(err, ErrScheduleRefused) {
		t.Errorf("another hand's resume through a fresh sign-in answered %v, want it refused", err)
	}

	// ANOTHER HAND THROUGH A SIGN-IN SINCE may change it, which leaves it paused by its revocation.
	if edited, err := edit(byRevoked, schedule.Attribution{Client: "mcp-client",
		Credential: schedule.SessionCredential(fresh)},
		func(s *schedule.Schedule) { s.Prompt = "Fix two flaky tests." }); err != nil || !edited.Paused() ||
		edited.PausedBy == "" {
		t.Fatalf("another hand's change through a fresh sign-in left %+v (%v), want it changed and still paused",
			edited, err)
	}

	resumed, err := edit(byRevoked, schedule.Attribution{Client: "session", OwnHand: true,
		Credential: schedule.SessionCredential(fresh)}, resume)
	if err != nil || resumed.Paused() || resumed.PausedBy != "" || !resumed.RevokedAt.IsZero() {
		t.Fatalf("its owner's own resume left %+v (%v), want it resumed and its revocation's record cleared",
			resumed, err)
	}

	if got, err := a.Schedule(ctx, byRevoked.ID); err != nil || got.Paused() || got.PausedBy != "" {
		t.Fatalf("read back, the resumed schedule is %+v (%v)", got, err)
	}
}

// A CREDENTIAL A SCHEDULE NAMES IS KEPT PAST ITS RETENTION (#1421), so revoking its person still
// reaches it: a session or token ended long ago is forgotten only once no schedule not deleted names it.
func TestACredentialAScheduleNamesOutlivesItsRetention(t *testing.T) {
	t.Parallel()

	a, clock, _, _ := scheduled(t)
	ctx := t.Context()
	now := clock.now()

	const named, unnamed = "40000000000000000000000000000001", "40000000000000000000000000000002"

	for _, id := range []string{named, unnamed} {
		if err := a.CreateEdgeSession(ctx, sessionFor(id, "octocat", now)); err != nil {
			t.Fatalf("CreateEdgeSession: %v", err)
		}
	}

	req := scheduleRequest("kept")
	req.By = schedule.Attribution{Client: "session", OwnHand: true, Credential: schedule.SessionCredential(named)}

	if _, err := a.CreateSchedule(ctx, req, schedule.Quotas{Schedules: 5, ConcurrentRuns: 2, RunsPerDay: 24}); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	for _, id := range []string{named, unnamed} {
		if _, err := a.EndEdgeSession(ctx, id, EdgeSignedOut, "octocat"); err != nil {
			t.Fatal(err)
		}
	}

	if n, err := a.ForgetEdgeSessionsBefore(ctx, now.Add(48*time.Hour)); err != nil || n != 1 {
		t.Fatalf("ForgetEdgeSessionsBefore forgot %d (%v), want the one no schedule names", n, err)
	}

	if _, paused, err := a.RevokeEdgeSessionsOf(ctx, "github", "octocat", "operator"); err != nil || len(paused) != 1 {
		t.Errorf("revoking the person past retention paused %v (%v), want the schedule its kept session made",
			paused, err)
	}
}

// A REFRESH TOKEN PRESENTED AGAIN PAUSES WHATEVER ENDED ITS GRANT FIRST (#1421): whoever holds a token
// can sign it out first, so its client's own revocation never launders the sign it was stolen.
func TestAReusedRefreshPausesWhateverEndedItsGrantFirst(t *testing.T) {
	t.Parallel()

	a, clock, _, _ := scheduled(t)
	ctx := t.Context()
	now := clock.now()

	const signedOut, live = "50000000000000000000000000000001", "50000000000000000000000000000002"

	signedInAt(t, a, now)

	room := schedule.Quotas{Schedules: 5, ConcurrentRuns: 2, RunsPerDay: 24}
	made := map[string]schedule.Schedule{}

	for _, id := range []string{signedOut, live} {
		if err := a.CreateEdgeToken(ctx, tokenFor(id, now), 100); err != nil {
			t.Fatalf("CreateEdgeToken: %v", err)
		}

		req := scheduleRequest("by-" + id[len(id)-1:])
		req.By = schedule.Attribution{Client: "billet-cli", OwnHand: true, Credential: schedule.TokenCredential(id)}

		s, err := a.CreateSchedule(ctx, req, room)
		if err != nil {
			t.Fatalf("CreateSchedule: %v", err)
		}

		made[id] = s
	}

	if _, err := a.EndEdgeToken(ctx, signedOut, EdgeTokenClientRevoked, "client"); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{signedOut, live} {
		if _, err := a.EndEdgeToken(ctx, id, EdgeTokenRefreshReused, "billet"); err != nil {
			t.Fatal(err)
		}
	}

	for id, want := range map[string]bool{signedOut: true, live: true} {
		got, err := a.Schedule(ctx, made[id].ID)
		if err != nil {
			t.Fatal(err)
		}

		if paused := got.PausedBy != ""; paused != want {
			t.Errorf("a refresh presented again of token %s paused its schedule %t, want %t", id, paused, want)
		}
	}
}

// A SCHEDULE TWO REVOKED CREDENTIALS REACH IS ONE SCHEDULE PAUSED (#1421): made by one of a person's
// sessions and changed by another, it is counted once when both are revoked.
func TestAScheduleTwoRevokedCredentialsReachIsCountedOnce(t *testing.T) {
	t.Parallel()

	a, clock, _, _ := scheduled(t)
	ctx := t.Context()
	now := clock.now()

	const maker, changer = "60000000000000000000000000000001", "60000000000000000000000000000002"

	for _, id := range []string{maker, changer} {
		if err := a.CreateEdgeSession(ctx, sessionFor(id, "octocat", now)); err != nil {
			t.Fatalf("CreateEdgeSession: %v", err)
		}
	}

	req := scheduleRequest("twice")
	req.By = schedule.Attribution{Client: "session", OwnHand: true, Credential: schedule.SessionCredential(maker)}

	s, err := a.CreateSchedule(ctx, req, schedule.Quotas{Schedules: 5, ConcurrentRuns: 2, RunsPerDay: 24})
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	if _, err := a.EditSchedule(ctx, s.ID, s.Epoch, schedule.Attribution{Client: "session", OwnHand: true,
		Credential: schedule.SessionCredential(changer)}, func(s *schedule.Schedule) error {
		s.Prompt = "Fix it twice."

		return nil
	}); err != nil {
		t.Fatalf("EditSchedule: %v", err)
	}

	if _, paused, err := a.RevokeEdgeSessionsOf(ctx, "github", "octocat", "operator"); err != nil || len(paused) != 1 {
		t.Errorf("revoking both its sessions paused %v (%v), want the one schedule once", paused, err)
	}
}
