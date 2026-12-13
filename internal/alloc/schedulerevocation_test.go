package alloc

import (
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/schedule"
)

// A REVOKED CREDENTIAL PAUSES THE SCHEDULES IT MADE OR LAST CHANGED (#1421), in the revocation's own
// transaction, each naming it: a token revoked, a token whose refresh token was reused, and a session
// revoked, one at a time or many at once. An ordinary end (a token's refreshes spent, a sign-out)
// pauses nothing, nor does anything reach a schedule made through a credential billet keeps no row
// of. Only its owner's own hand resumes a schedule a revocation paused.
func TestARevokedCredentialPausesTheSchedulesItMadeOrChanged(t *testing.T) {
	t.Parallel()

	a, clock, _, _ := scheduled(t)
	ctx := t.Context()
	now := clock.now()

	const (
		revokedToken  = "10000000000000000000000000000001"
		reusedToken   = "10000000000000000000000000000002"
		spentToken    = "10000000000000000000000000000003"
		maker         = "20000000000000000000000000000001"
		signedOut     = "20000000000000000000000000000002"
		revokedLater  = "20000000000000000000000000000003"
		revokedSingly = "20000000000000000000000000000004"
	)

	signedInAt(t, a, now)

	for _, id := range []string{revokedToken, reusedToken, spentToken} {
		if err := a.CreateEdgeToken(ctx, tokenFor(id, now), 100); err != nil {
			t.Fatalf("CreateEdgeToken: %v", err)
		}
	}

	for _, id := range []string{maker, signedOut, revokedLater, revokedSingly} {
		if err := a.CreateEdgeSession(ctx, sessionFor(id, "octocat", now)); err != nil {
			t.Fatalf("CreateEdgeSession: %v", err)
		}
	}

	room := schedule.Quotas{Schedules: 10, ConcurrentRuns: 2, RunsPerDay: 24}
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

	byRevoked := made("by-revoked", schedule.TokenCredential(revokedToken))
	bySpent := made("by-spent", schedule.TokenCredential(spentToken))
	bySignedOut := made("by-signed-out", schedule.SessionCredential(signedOut))
	byLater := made("by-later", schedule.SessionCredential(revokedLater))
	bySingly := made("by-singly", schedule.SessionCredential(revokedSingly))
	byIssuer := made("by-issuer", "")

	// MADE BY ONE SESSION, CHANGED SINCE BY A TOKEN that is not its owner's own hand.
	changed := made("changed", schedule.SessionCredential(maker))

	changed, err := a.EditSchedule(ctx, changed.ID, changed.Epoch, schedule.Attribution{Client: "mcp-client",
		Credential: schedule.TokenCredential(reusedToken)}, func(s *schedule.Schedule) error {
		s.Prompt = "Fix every flaky test."

		return nil
	})
	if err != nil {
		t.Fatalf("EditSchedule: %v", err)
	}

	pausedBy := func(s schedule.Schedule) string {
		t.Helper()

		got, err := a.Schedule(ctx, s.ID)
		if err != nil {
			t.Fatalf("Schedule %s: %v", s.Name, err)
		}

		if got.Paused() != (got.PausedBy != "") {
			t.Fatalf("schedule %s is paused %t by %q: a revocation's pause and its record go together", s.Name,
				got.Paused(), got.PausedBy)
		}

		return got.PausedBy
	}

	// ORDINARY ENDS pause nothing.
	if _, err := a.EndEdgeToken(ctx, spentToken, EdgeTokenRefreshesSpent, "billet"); err != nil {
		t.Fatal(err)
	}

	if _, err := a.EndEdgeSessionsOf(ctx, "github", "octocat-signed-out", EdgeSignedOut, "octocat"); err != nil {
		t.Fatal(err)
	}

	if _, err := a.EndEdgeSession(ctx, signedOut, EdgeSignedOut, "octocat"); err != nil {
		t.Fatal(err)
	}

	for _, s := range []schedule.Schedule{bySpent, bySignedOut} {
		if got := pausedBy(s); got != "" {
			t.Errorf("an ordinary end paused schedule %s (%q)", s.Name, got)
		}
	}

	// A TOKEN REVOKED, one at a time.
	if ended, err := a.EndEdgeToken(ctx, revokedToken, EdgeTokenRevoked, "octocat"); err != nil || !ended {
		t.Fatalf("EndEdgeToken: %t, %v", ended, err)
	}

	if got := pausedBy(byRevoked); got != schedule.TokenCredential(revokedToken) {
		t.Errorf("the revoked token's schedule is paused by %q, want the token", got)
	}

	// A TOKEN WHOSE REFRESH WAS REUSED, among a person's tokens ended at once: the schedule it last
	// changed, which a session made.
	if _, err := a.EndEdgeTokensOf(ctx, "octocat", EdgeTokenRefreshReused, "billet"); err != nil {
		t.Fatal(err)
	}

	if got := pausedBy(changed); got != schedule.TokenCredential(reusedToken) {
		t.Errorf("the schedule a reused token last changed is paused by %q, want the token", got)
	}

	// A SESSION REVOKED, one at a time and among every session at once.
	if _, err := a.EndEdgeSession(ctx, revokedSingly, EdgeRevoked, "octocat"); err != nil {
		t.Fatal(err)
	}

	if _, err := a.EndAllEdgeSessions(ctx, EdgeRevoked, "operator"); err != nil {
		t.Fatal(err)
	}

	for s, want := range map[*schedule.Schedule]string{
		&bySingly: schedule.SessionCredential(revokedSingly), &byLater: schedule.SessionCredential(revokedLater),
	} {
		if got := pausedBy(*s); got != want {
			t.Errorf("the revoked session's schedule %s is paused by %q, want %q", s.Name, got, want)
		}
	}

	// NOTHING BILLET KEEPS A ROW OF, nothing to revoke: never paused. Nor a schedule whose maker
	// ended ordinarily before every session was revoked.
	for _, s := range []schedule.Schedule{byIssuer, bySignedOut} {
		if got := pausedBy(s); got != "" {
			t.Errorf("schedule %s was paused by %q", s.Name, got)
		}
	}

	// RESUMED ONLY BY ITS OWNER'S OWN HAND; another hand may change it, which leaves it paused.
	held, err := a.Schedule(ctx, byRevoked.ID)
	if err != nil {
		t.Fatal(err)
	}

	resume := func(s *schedule.Schedule) error { s.PausedAt = time.Time{}; return nil }

	if _, err := a.EditSchedule(ctx, held.ID, held.Epoch, schedule.Attribution{Client: "mcp-client"},
		resume); !errors.Is(err, ErrScheduleRefused) {
		t.Fatalf("a resume by another hand answered %v, want it refused", err)
	}

	edited, err := a.EditSchedule(ctx, held.ID, held.Epoch, schedule.Attribution{Client: "mcp-client"},
		func(s *schedule.Schedule) error { s.Prompt = "Fix one flaky test."; return nil })
	if err != nil || !edited.Paused() || edited.PausedBy == "" {
		t.Fatalf("another hand's change left %+v (%v), want it changed and still paused by its revocation", edited,
			err)
	}

	resumed, err := a.EditSchedule(ctx, held.ID, edited.Epoch, schedule.Attribution{Client: "billet-cli",
		OwnHand: true}, resume)
	if err != nil || resumed.Paused() || resumed.PausedBy != "" {
		t.Fatalf("its owner's own resume left %+v (%v), want it resumed and its revocation's record cleared",
			resumed, err)
	}

	if got, err := a.Schedule(ctx, held.ID); err != nil || got.Paused() || got.PausedBy != "" {
		t.Fatalf("read back, the resumed schedule is %+v (%v)", got, err)
	}
}
