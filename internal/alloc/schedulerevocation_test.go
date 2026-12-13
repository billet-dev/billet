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
	)

	signedInAt(t, a, now)

	for _, id := range []string{revokedToken, reusedToken, spentToken, makerToken, pausedToken, laterToken} {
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
		revokedSingly: "octocat", lostByBillet: "octocat", otherSubject: "hubot", signedOutFirst: "octocat"} {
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
	} {
		if err := end(); err != nil {
			t.Fatal(err)
		}
	}

	for _, s := range []schedule.Schedule{bySpent, byClient, bySignedOut, bySignedOutFirst, byLost, byOther} {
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

	// A TOKEN REVOKED, one at a time; and one ended ordinarily first, revoked after: paused all the same.
	if ended, err := a.EndEdgeToken(ctx, revokedToken, EdgeTokenRevoked, "octocat"); err != nil || !ended {
		t.Fatalf("EndEdgeToken: %t, %v", ended, err)
	}

	if ended, err := a.EndEdgeToken(ctx, spentToken, EdgeTokenRevoked, "operator"); err != nil || ended {
		t.Fatalf("revoking a token whose refreshes were spent answered %t, %v; want nothing ended now", ended, err)
	}

	if ended, err := a.EndEdgeSession(ctx, signedOutFirst, EdgeRevoked, "operator"); err != nil || ended {
		t.Fatalf("revoking a session signed out first answered %t, %v; want nothing ended now", ended, err)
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

	if edited, err := edit(byRevoked, schedule.Attribution{Client: "mcp-client"},
		func(s *schedule.Schedule) { s.Prompt = "Fix two flaky tests." }); err != nil || !edited.Paused() ||
		edited.PausedBy == "" {
		t.Fatalf("another hand's change left %+v (%v), want it changed and still paused by its revocation", edited,
			err)
	}

	resumed, err := edit(byRevoked, schedule.Attribution{Client: "billet-cli", OwnHand: true}, resume)
	if err != nil || resumed.Paused() || resumed.PausedBy != "" {
		t.Fatalf("its owner's own resume left %+v (%v), want it resumed and its revocation's record cleared",
			resumed, err)
	}

	if got, err := a.Schedule(ctx, byRevoked.ID); err != nil || got.Paused() || got.PausedBy != "" {
		t.Fatalf("read back, the resumed schedule is %+v (%v)", got, err)
	}
}
